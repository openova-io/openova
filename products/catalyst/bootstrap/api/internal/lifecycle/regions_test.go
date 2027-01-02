package lifecycle

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
)

const (
	nrPrimary   = "hw-mct1-prod"
	nrSecondary = "hw-sll1-prod"
	nrNew       = "hw-dxb1-prod"
	nrBody      = `{"code":"dxb1","role":"secondary","workerCount":3}`
	nrRegistry  = "registry.sov.example.test"
	nrRoute     = "/api/v1/sovereign/infrastructure/regions"
	nrListOne   = `[{"cloudRegion":"hw-mct1-prod","workerCount":2},{"cloudRegion":"hw-sll1-prod","workerCount":2}]`
	nrNamesOne  = `["hw-mct1-prod","hw-sll1-prod"]`
)

// nrEntries is the variable regions of the hand-over: two regions in one
// cloud region.
var nrEntries = nrList("mct1", "sll1")

// nrList is a variable regions of the codes, every region in the cloud
// region me-east-1, the first primary, the zones a, b, c and on.
func nrList(codes ...string) string {
	items := make([]string, len(codes))
	for i, c := range codes {
		role := map[bool]string{true: "primary", false: "secondary"}[i == 0]
		items[i] = fmt.Sprintf(`{"code":%q,"cloud_region":"me-east-1","availability_zone":"me-east-1%c","role":%q,"worker_count":2}`, c, rune('a'+i), role)
	}
	return "[" + strings.Join(items, ",") + "]"
}

func nrDir(region string) string { return "clusters/" + kkFQDN + "/regions/" + region + "/" + rootDir }

// nrInputs is the ConfigMap catalyst-infra/<name> whose inputs are vars.
func nrInputs(name, vars string) []byte {
	return []byte("apiVersion: v1\ndata:\n  inputs.auto.tfvars.json: '" + vars + "'\nkind: ConfigMap\nmetadata:\n  annotations:\n" +
		"    catalyst.openova.io/change-id: seed\n  name: " + name + "\n  namespace: catalyst-infra\n")
}

// nrMesh is the ClusterMesh of the hand-over: name and id of each region.
var nrMesh = [][2]string{{"mesh-mct", "1"}, {"mesh-sll", "2"}}

// nrPeers is CILIUM_MESH_PEERS_JSON of the region with the ClusterMesh name
// mesh: every hand-over region but itself, as huawei/main.tf writes it.
func nrPeers(mesh string) string {
	var items []string
	for _, m := range nrMesh {
		if m[0] != mesh {
			items = append(items, `{"ips":["203.0.113.`+m[1]+`"],"name":"`+m[0]+`","port":2379}`)
		}
	}
	return "[" + strings.Join(items, ",") + "]"
}

// nrLBLocationKey is a cloud plug-in's load balancer location, classed by
// providerKeyClasses.
const nrLBLocationKey = "HCLOUD_LB_LOCATION"

// nrLeftOut is the data of nrVars without the keys of class left out.
func nrLeftOut(data map[string]string) map[string]string {
	for k, c := range variableClasses {
		if c == classLeftOut {
			delete(data, k)
		}
	}
	return data
}

// nrVars is the data of a region's sovereign-variables as the hand-over
// commits it: the region consumes the registry of its origin.
func nrVars(region, role, mesh, meshID string) map[string]string {
	return map[string]string{"CILIUM_K8S_SERVICE_HOST": "api." + region + ".internal", "SOVEREIGN_LB_IP": "198.51.100." + meshID,
		"CILIUM_LB_IPAM_CIDRS": "203.0.113." + meshID + "/32", "SECONDARY_HR_SUSPEND": fmt.Sprint(role != "primary"),
		"SECONDARY_EDGE_SUSPEND": fmt.Sprint(role == "primary"), peersKey: nrPeers(mesh), "CLOUD_REGION": "me-east-1",
		"SOVEREIGN_CONSOLE_LB_IP": "192.0.2.10", regionRoleKey: role, "SOVEREIGN_REGION_KEY": region, "SOVEREIGN_REGION_CANONICAL_LABEL": region,
		"SOVEREIGN_REGION_ID": region, "SOVEREIGN_PRIMARY_REGION": nrPrimary, "SOVEREIGN_REPLICA_REGION": nrSecondary, meshNameKey: mesh,
		meshIDKey: meshID, localRegistryKey: nrRegistry, "REGISTRY_HOST": "harbor.origin.example.test", "REGISTRY_SCHEME": "http",
		"SOVEREIGN_CONSUME": "origin", "ORIGIN_REGISTRY_HOST": "harbor.origin.example.test", "ORIGIN_PARENT_FQDN": "origin.example.test",
		"ORIGIN_PROXY_ENDPOINTS_JSON": `{"harbor":"10.0.0.1"}`, "ORIGIN_PARENT_MODEL_UPSTREAM": "true", regionsJSONKey: nrListOne,
		configuredRegionsKey: nrNamesOne, "MODEL_PLANE_EMBEDDINGS": "false",
		"REGION_POD_CIDR": "10.5" + meshID + ".0.0/16", "REGION_CLOUD_ROUTES": "true"}
}

func nrDoc(t *testing.T, data map[string]string) []byte {
	t.Helper()
	b, err := yaml.Marshal(map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "data": data,
		"metadata": map[string]interface{}{"name": "sovereign-variables", "namespace": "flux-system",
			"annotations": map[string]string{changeIDAnnotation: "seed", substituteAnnotation: "disabled"}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// nrFiles is the repository a test seeds, by path.
type nrFiles map[string][]byte

// nrSeed is the hand-over of two regions, the primary and the secondary
// folder given, each holding the base Workspace and a unit Workspace whose
// inputs carry the variable regions. The secondary holds the root
// Kustomizations a new region copies, but not sovereign-tls.yaml.
func nrSeed(t *testing.T, secondary string) nrFiles {
	t.Helper()
	f := nrFiles{}
	for _, r := range []struct{ region, role, mesh, id string }{{nrPrimary, "primary", "mesh-mct", "1"}, {secondary, "secondary", "mesh-sll", "2"}} {
		d := nrDir(r.region)
		f[d+"workspace-sovereign-base.yaml"] = winSeed(false)
		f[d+"kustomization.yaml"] = []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- sovereign-variables.yaml\n" +
			"- workspace-sovereign-base.yaml\n- sovereign-base-inputs.yaml\n- workspace-unit-web.yaml\n- unit-web-inputs.yaml\n")
		f[d+"sovereign-variables.yaml"] = nrDoc(t, nrVars(r.region, r.role, r.mesh, r.id))
	}
	f.setList(nrEntries)
	for _, name := range []string{"source-catalog.yaml", "bootstrap-kit.yaml", "bootstrap-kit-crs.yaml"} {
		f[nrDir(secondary)+name] = []byte("apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: " +
			strings.TrimSuffix(name, ".yaml") + "\n  namespace: flux-system\nspec:\n  path: ./clusters/_template/\n")
	}
	return f
}

// setList makes list the variable regions of every base and unit inputs file.
func (f nrFiles) setList(list string) {
	for _, region := range []string{nrPrimary, nrSecondary, "hw-prod", "hw--prod", "hw-sll1-dev", "hw-12-prod"} {
		d := nrDir(region)
		if _, ok := f[d+"workspace-sovereign-base.yaml"]; ok {
			f[d+"sovereign-base-inputs.yaml"] = nrInputs("sovereign-base-inputs", `{"flavor":"s6.large","regions":`+list+`,"variables":{"SOVEREIGN_CONSUME":"local","REGISTRY_PULL_USER":"robot$pull"}}`)
			f[d+"unit-web-inputs.yaml"] = nrInputs("unit-web-inputs", `{"regions":`+list+`,"replicas":2}`)
		}
	}
}

// setVar sets, or with drop removes, one key of a region's sovereign-variables.
func (f nrFiles) setVar(t *testing.T, region, key, value string, drop bool) {
	t.Helper()
	var doc map[string]interface{}
	if err := yaml.Unmarshal(f[kkPath(region)], &doc); err != nil {
		t.Fatal(err)
	}
	data, _ := doc["data"].(map[string]interface{})
	if drop {
		delete(data, key)
	} else {
		data[key] = value
	}
	b, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	f[kkPath(region)] = b
}

func nrWriter(t *testing.T, f nrFiles) *fake.Writer {
	w := fake.New()
	t.Cleanup(w.Close)
	for path, content := range f {
		w.Put(FleetRepo, path, content)
	}
	return w
}

// nrShared is a profile whose regions share the cloud region me-east-1,
// which has no default zone.
func nrShared() *cloudprofile.Profile {
	p := &cloudprofile.Profile{Metadata: cloudprofile.Metadata{Name: "shared"}}
	p.Spec.Capabilities.MultiRegion = true
	p.Spec.Regions = []cloudprofile.Region{{Code: "me-east-1", Zones: []string{"me-east-1a", "me-east-1b"}}}
	return p
}

// nrImage is nrShared on a cloud whose control plane boots from a machine image.
func nrImage() *cloudprofile.Profile {
	p := nrShared()
	p.Spec.Bootstrap.ControlPlaneNeedsNodeContent = true
	return p
}

// nrContent pins node content v in the base inputs of both regions.
func nrContent(v string) func(*testing.T, nrFiles) {
	return func(_ *testing.T, f nrFiles) {
		for _, region := range []string{nrPrimary, nrSecondary} {
			f[nrDir(region)+"sovereign-base-inputs.yaml"] = nrInputs("sovereign-base-inputs", `{"flavor":"s6.large","node_content_version":"`+v+`","regions":`+nrEntries+`,"variables":{"SOVEREIGN_CONSUME":"local","REGISTRY_PULL_USER":"robot$pull"}}`)
		}
	}
}

// TestARegionBootsFromANodeContentThatKnowsTheOwnRegistry: the version the
// engine API asks for is the one the node content states, and the content of
// this tree has it.
func TestARegionBootsFromANodeContentThatKnowsTheOwnRegistry(t *testing.T) {
	data, err := os.ReadFile("../../../../../../infra/node-content/manifest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		ContentVersion string `json:"contentVersion"`
		Program        struct {
			Since string `json:"bootsFromOwnRegistrySince"`
		} `json:"program"`
	}
	if err := yaml.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if m.Program.Since != ownBootContent || contentOlder(m.ContentVersion, ownBootContent) {
		t.Errorf("the node content %s states %q, the route asks for %s", m.ContentVersion, m.Program.Since, ownBootContent)
	}
	for v, older := range map[string]bool{"v1.35.10-k3s1-10": false, "v1.35.10-k3s1-8": true, "v1.36.0-k3s1-1": false, "v1.9.99-k3s1-50": true, "v1.35.10-k3s2-1": false, "": true} {
		if contentOlder(v, ownBootContent) != older {
			t.Errorf("%q older than %s: want %v", v, ownBootContent, older)
		}
	}
	f := nrSeed(t, nrSecondary)
	nrContent(ownBootContent)(t, f)
	if rec := nrDo(t, nrNewRoute(nrWriter(t, f), nrReader(nrImage(), nil)), kkOwner, nrBody); rec.Code >= 300 {
		t.Errorf("a region on node content %s: %d %s", ownBootContent, rec.Code, rec.Body)
	}
}

// nrSeparate is a profile whose regions are separate cloud regions, listing
// dxb1 with the default zone dxb1-b.
func nrSeparate() *cloudprofile.Profile {
	p := &cloudprofile.Profile{Metadata: cloudprofile.Metadata{Name: "separate"}}
	p.Spec.Capabilities.MultiCloudRegion = true
	p.Spec.Regions = []cloudprofile.Region{{Code: "me-east-1"}, {Code: "dxb1", Zones: []string{"dxb1-a", "dxb1-b"}, DefaultZone: "dxb1-b"}}
	return p
}

func nrReader(p *cloudprofile.Profile, err error) func(context.Context) (*cloudprofile.Profile, error) {
	return func(context.Context) (*cloudprofile.Profile, error) { return p, err }
}

func nrNewRoute(g gitwrite.Writer, profile func(context.Context) (*cloudprofile.Profile, error)) *RegionsRoute {
	return &RegionsRoute{Git: g, FQDN: kkFQDN, Now: func() time.Time { return winNow }, Profile: profile, K3s: okOrigin()}
}

func nrDo(t *testing.T, route *RegionsRoute, claims *auth.Claims, body string) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	router.Post(nrRoute, route.Add)
	req := httptest.NewRequest(http.MethodPost, nrRoute, strings.NewReader(body))
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func nrObj(t *testing.T, w *fake.Writer, path string) map[string]interface{} {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var o map[string]interface{}
	if err := yaml.Unmarshal(b, &o); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return o
}

func nrAnnotation(o map[string]interface{}, key string) string {
	meta, _ := o["metadata"].(map[string]interface{})
	a, _ := meta["annotations"].(map[string]interface{})
	s, _ := a[key].(string)
	return s
}

func nrData(t *testing.T, w *fake.Writer, path string) map[string]string {
	t.Helper()
	data, _ := nrObj(t, w, path)["data"].(map[string]interface{})
	out := map[string]string{}
	for k, v := range data {
		out[k], _ = v.(string)
	}
	return out
}

func nrInputVars(t *testing.T, w *fake.Writer, path string) map[string]json.RawMessage {
	t.Helper()
	var vars map[string]json.RawMessage
	if err := json.Unmarshal([]byte(nrData(t, w, path)[inputsKey]), &vars); err != nil {
		t.Fatalf("%s inputs: %v", path, err)
	}
	return vars
}

// nrNewPaths is the files of the new region's folder a commit writes when
// the template holds the three root Kustomizations.
func nrNewPaths(region string) []string {
	d := nrDir(region)
	return []string{d + "sovereign-variables.yaml", d + "source-catalog.yaml", d + "bootstrap-kit.yaml", d + "bootstrap-kit-crs.yaml", d + "kustomization.yaml"}
}

// One commit writes the new entry into every inputs file and every region's
// lists, opens the windows and makes the folder from the first secondary's.
func TestRegionsAddCommitsOneChange(t *testing.T) {
	w := nrWriter(t, nrSeed(t, nrSecondary))
	rec := nrDo(t, nrNewRoute(w, nrReader(nrShared(), nil)), kkOwner, nrBody)
	paths := []string{winPath(nrPrimary), inPath(nrPrimary), winPath(nrSecondary), inPath(nrSecondary),
		nrDir(nrPrimary) + "unit-web-inputs.yaml", nrDir(nrSecondary) + "unit-web-inputs.yaml", kkPath(nrPrimary), kkPath(nrSecondary)}
	paths = append(paths, nrNewPaths(nrNew)...)
	winAccepted(t, w, rec, paths, "add-region: "+nrNew)
	var resp struct{ Region string }
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Region != nrNew {
		t.Fatalf("response %s, want region %s", rec.Body, nrNew)
	}
	changeID := nrAnnotation(nrObj(t, w, winPath(nrPrimary)), changeIDAnnotation)
	if changeID == "" || changeID == "seed" {
		t.Fatalf("change id %q", changeID)
	}
	for _, p := range paths {
		if got := nrAnnotation(nrObj(t, w, p), changeIDAnnotation); got != changeID && !strings.HasSuffix(p, "/kustomization.yaml") {
			t.Fatalf("%s change id %q, want %q", p, got, changeID)
		}
	}
	for _, region := range []string{nrPrimary, nrSecondary} {
		d := winRead(t, w, region)
		if d.Metadata.Annotations[WindowAnnotation] != "2026-12-17T18:00:00Z" ||
			!reflect.DeepEqual(d.Spec.ManagementPolicies, []string{"Observe", "Create", "Update", "LateInitialize"}) {
			t.Fatalf("%s window %q policies %v", region, d.Metadata.Annotations[WindowAnnotation], d.Spec.ManagementPolicies)
		}
	}
	wantList := strings.TrimSuffix(nrEntries, "]") +
		`,{"availability_zone":"me-east-1b","cloud_region":"me-east-1","code":"dxb1","role":"secondary","worker_count":3}]`
	for _, p := range paths[:6] {
		if p == winPath(nrPrimary) || p == winPath(nrSecondary) {
			continue
		}
		vars := nrInputVars(t, w, p)
		if string(vars[regionsVar]) != wantList {
			t.Fatalf("%s regions\n%s\nwant\n%s", p, vars[regionsVar], wantList)
		}
		if strings.HasSuffix(p, "unit-web-inputs.yaml") && string(vars["replicas"]) != "2" ||
			strings.HasSuffix(p, BaseInputsFile) && string(vars["flavor"]) != `"s6.large"` {
			t.Fatalf("%s lost a variable: %v", p, vars)
		}
	}
	lists := map[string]string{
		regionsJSONKey:       strings.TrimSuffix(nrListOne, "]") + `,{"cloudRegion":"hw-dxb1-prod","workerCount":3}]`,
		configuredRegionsKey: `["hw-mct1-prod","hw-sll1-prod","hw-dxb1-prod"]`,
	}
	for _, r := range []struct{ region, role, mesh, id string }{{nrPrimary, "primary", "mesh-mct", "1"}, {nrSecondary, "secondary", "mesh-sll", "2"}} {
		want := nrVars(r.region, r.role, r.mesh, r.id)
		maps.Copy(want, lists)
		if got := nrData(t, w, kkPath(r.region)); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s variables\n%v\nwant\n%v", r.region, got, want)
		}
	}
	want := nrLeftOut(nrVars(nrNew, "secondary", "mesh-dxb", "3"))
	maps.Copy(want, lists)
	maps.Copy(want, map[string]string{"SOVEREIGN_CONSUME": "local", "REGISTRY_SCHEME": "https", "ORIGIN_REGISTRY_HOST": "",
		"ORIGIN_REGISTRY_SCHEME": "https", "ORIGIN_REGISTRY_CA_B64": "", "ORIGIN_PROXY_ENDPOINTS_JSON": "{}", "ORIGIN_PARENT_FQDN": "",
		"ORIGIN_PARENT_API_URL": "", "ORIGIN_PARENT_MODEL_URL": "", "ORIGIN_PARENT_MODEL_UPSTREAM": "false", "ORIGIN_PARENT_NOTIFY_URL": "", "REGISTRY_HOST": nrRegistry,
		// The mesh is on: a replica and a peer list (tftpl:686-690).
		"CILIUM_MESH_ENABLED": "true", "CILIUM_MESH_AUTH_MODE": "cluster"})
	maps.Copy(want, nrFill(nrNew))
	newDoc := nrObj(t, w, nrNewPaths(nrNew)[0])
	// The search for the template region's values runs first, to fail on its own.
	nrNoTemplateValue(t, nrData(t, w, nrNewPaths(nrNew)[0]))
	if got := nrData(t, w, nrNewPaths(nrNew)[0]); !reflect.DeepEqual(got, want) {
		t.Fatalf("new variables\n%v\nwant\n%v", got, want)
	}
	if nrAnnotation(newDoc, substituteAnnotation) != "disabled" {
		t.Fatalf("new variables are substituted: %v", newDoc["metadata"])
	}
	// The keys of class left out stay live as the first boot wrote them.
	if nrAnnotation(newDoc, ssaAnnotation) != "Merge" {
		t.Fatalf("new variables take the first boot's keys away: %v", newDoc["metadata"])
	}
	tmpl := nrObj(t, w, nrDir(nrSecondary)+"bootstrap-kit.yaml")
	copied := nrObj(t, w, nrDir(nrNew)+"bootstrap-kit.yaml")
	tmpl["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{changeIDAnnotation: changeID}
	if !reflect.DeepEqual(copied, tmpl) {
		t.Fatalf("copied Kustomization %v, want %v", copied, tmpl)
	}
	k := nrObj(t, w, nrDir(nrNew)+"kustomization.yaml")
	if !reflect.DeepEqual(k["resources"], []interface{}{"sovereign-variables.yaml", "source-catalog.yaml", "bootstrap-kit.yaml", "bootstrap-kit-crs.yaml"}) ||
		k["kind"] != "Kustomization" || k["apiVersion"] != "kustomize.config.k8s.io/v1beta1" {
		t.Fatalf("new kustomization %v", k)
	}
}

// nrFill is what every added region's document says of its registry: its own,
// with its own database and path, filled from the writer region's.
func nrFill(region string) map[string]string {
	return map[string]string{registryPerRegionKey: "true", "SOVEREIGN_HARBOR_PG_OWN_CLUSTER": "true",
		"SOVEREIGN_HARBOR_PG_HOST": "harbor-pg-rw.harbor.svc.cluster.local", "SOVEREIGN_HARBOR_PG_SECRET": "harbor-region-database-secret",
		"SOVEREIGN_REGISTRY_STORAGE_PATH": "regions/" + region, "SOVEREIGN_REGISTRY_FILL": "true",
		"RELEASE_SYNC_DNS_POLICY": "Default", "RELEASE_SYNC_SCHEDULE": "*/10 * * * *"}
}

// nrNoTemplateValue fails on a key of class left out or on the template region's own value; only the
// lists of every region, the keys naming another region and the peer list may name it, as a member.
func nrNoTemplateValue(t *testing.T, got map[string]string) {
	t.Helper()
	all := fmt.Sprint(got)
	for _, own := range []string{"api." + nrSecondary + ".internal", "198.51.100.2", "203.0.113.2/32"} {
		if strings.Contains(all, own) {
			t.Fatalf("new variables hold the template region's %q:\n%s", own, all)
		}
	}
	for k, v := range got {
		if variableClasses[k] == classLeftOut {
			t.Fatalf("new variables hold %s, a key the region's first boot writes", k)
		}
		if crossRegionKeys[k] || k == regionsJSONKey || k == configuredRegionsKey || k == peersKey {
			continue
		}
		if v == "2" || strings.Contains(v, "sll1") || strings.Contains(v, "mesh-sll") {
			t.Fatalf("new variables %s=%q is the template region's own", k, v)
		}
	}
}

// nrLast is the new entry of the variable regions of the primary's inputs.
func nrLast(t *testing.T, w *fake.Writer) map[string]interface{} {
	t.Helper()
	var list []map[string]interface{}
	if err := json.Unmarshal(nrInputVars(t, w, inPath(nrPrimary))[regionsVar], &list); err != nil || len(list) == 0 {
		t.Fatalf("regions: %v", err)
	}
	return list[len(list)-1]
}

// Each accepted combination (bounds of the body and the ClusterMesh id, the unit, template, profile,
// zone, region count and peer variants) commits one change.
func TestRegionsAddAccepted(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		seed       func(t *testing.T, f nrFiles)
		profile    *cloudprofile.Profile
		paths      int
		check      func(t *testing.T, w *fake.Writer)
	}{
		{name: "no worker", body: `{"code":"dxb1","role":"secondary","workerCount":0}`, check: func(t *testing.T, w *fake.Writer) {
			if nrLast(t, w)["worker_count"] != float64(0) || !strings.HasSuffix(nrData(t, w, kkPath(nrPrimary))[regionsJSONKey], `"workerCount":0}]`) {
				t.Fatalf("entry %v", nrLast(t, w))
			}
		}},
		{name: "fifty workers", body: `{"code":"dxb1","role":"secondary","workerCount":50}`, check: func(t *testing.T, w *fake.Writer) {
			if nrLast(t, w)["worker_count"] != float64(50) {
				t.Fatalf("entry %v", nrLast(t, w))
			}
		}},
		{name: "ClusterMesh id 255", seed: func(t *testing.T, f nrFiles) { f.setVar(t, nrPrimary, meshIDKey, "253", false) }, check: func(t *testing.T, w *fake.Writer) {
			if got := nrData(t, w, nrNewPaths(nrNew)[0])[meshIDKey]; got != "255" {
				t.Fatalf("mesh id %q", got)
			}
		}},
		{name: "unit without regions", paths: 11, seed: func(t *testing.T, f nrFiles) {
			for _, r := range []string{nrPrimary, nrSecondary} {
				f[nrDir(r)+"unit-web-inputs.yaml"] = nrInputs("unit-web-inputs", `{"replicas":2}`)
			}
		}},
		{name: "template without region id", seed: func(t *testing.T, f nrFiles) { f.setVar(t, nrSecondary, "SOVEREIGN_REGION_ID", "", true) }, check: func(t *testing.T, w *fake.Writer) {
			d := nrData(t, w, nrNewPaths(nrNew)[0])
			if _, held := d["SOVEREIGN_REGION_ID"]; held || d["SOVEREIGN_REGION_KEY"] != nrNew {
				t.Fatalf("new variables %v", d)
			}
		}},
		{name: "separate cloud regions", profile: nrSeparate(), check: func(t *testing.T, w *fake.Writer) {
			if e := nrLast(t, w); e["cloud_region"] != "dxb1" || e["availability_zone"] != "dxb1-b" {
				t.Fatalf("entry %v", e)
			}
		}},
		{name: "default zone", profile: func() *cloudprofile.Profile { p := nrShared(); p.Spec.Regions[0].DefaultZone = "me-east-1c"; return p }(), check: func(t *testing.T, w *fake.Writer) {
			if e := nrLast(t, w); e["cloud_region"] != "me-east-1" || e["availability_zone"] != "me-east-1c" {
				t.Fatalf("entry %v", e)
			}
		}},
		{name: "five regions", seed: func(t *testing.T, f nrFiles) { f.setList(nrList("mct1", "sll1", "abc1", "def1", "ghi1")) }, check: func(t *testing.T, w *fake.Writer) {
			if got := nrData(t, w, nrNewPaths(nrNew)[0])[meshIDKey]; got != "6" || nrLast(t, w)["availability_zone"] != "me-east-1e" {
				t.Fatalf("mesh id %q entry %v", got, nrLast(t, w))
			}
		}},
		{name: "base in the primary only", paths: 10, seed: func(t *testing.T, f nrFiles) { delete(f, winPath(nrSecondary)); delete(f, inPath(nrSecondary)) }},
		{name: "template with sovereign-tls", paths: 14, seed: func(t *testing.T, f nrFiles) {
			f[nrDir(nrSecondary)+"sovereign-tls.yaml"] = []byte("apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: sovereign-tls\n" +
				"  namespace: flux-system\nspec:\n  path: ./clusters/_template/\n")
		}, check: func(t *testing.T, w *fake.Writer) {
			res, _ := nrObj(t, w, nrDir(nrNew)+"kustomization.yaml")["resources"].([]interface{})
			id := nrAnnotation(nrObj(t, w, nrNewPaths(nrNew)[0]), changeIDAnnotation)
			if len(res) != 5 || res[4] != "sovereign-tls.yaml" || id == "" || id == "seed" ||
				nrAnnotation(nrObj(t, w, nrDir(nrNew)+"sovereign-tls.yaml"), changeIDAnnotation) != id {
				t.Fatalf("resources %v, change id %q", res, id)
			}
		}},
		{name: "template naming itself in the cross-region keys", seed: func(t *testing.T, f nrFiles) {
			for _, k := range []string{"SOVEREIGN_PRIMARY_REGION", "SOVEREIGN_WRITER_REGION_ID", "QA_PRIMARY_REGION"} {
				f.setVar(t, nrSecondary, k, nrSecondary, false)
			}
		}, check: func(t *testing.T, w *fake.Writer) {
			// The primary is the first of the list (:1350), the replica the
			// second (:1351); the other two are copied.
			d := nrData(t, w, nrNewPaths(nrNew)[0])
			for k, want := range map[string]string{"SOVEREIGN_PRIMARY_REGION": nrPrimary, "SOVEREIGN_REPLICA_REGION": nrSecondary,
				"SOVEREIGN_WRITER_REGION_ID": nrSecondary, "QA_PRIMARY_REGION": nrSecondary} {
				if d[k] != want {
					t.Fatalf("new %s %q, want %s", k, d[k], want)
				}
			}
		}},
		{name: "Hetzner load balancer location", seed: func(t *testing.T, f nrFiles) { f.setVar(t, nrSecondary, nrLBLocationKey, "fsn1", false) }, check: func(t *testing.T, w *fake.Writer) {
			if got := nrData(t, w, nrNewPaths(nrNew)[0])[nrLBLocationKey]; got != "me-east-1" {
				t.Fatalf("new %s %q, want the new region's me-east-1", nrLBLocationKey, got)
			}
		}},
		{name: "sign-in mail through the parent", seed: func(t *testing.T, f nrFiles) {
			// MAIL_MODE is copied, so the parent it names must come with it (ADR-0044).
			f.setVar(t, nrSecondary, "MAIL_MODE", "parent", false)
			f.setVar(t, nrSecondary, "ORIGIN_PARENT_FQDN", "parent.example.org", false)
			f.setVar(t, nrSecondary, "ORIGIN_PARENT_NOTIFY_URL", "https://notification.example.org", false)
		}, check: func(t *testing.T, w *fake.Writer) {
			d := nrData(t, w, nrNewPaths(nrNew)[0])
			if d["MAIL_MODE"] != "parent" || d["ORIGIN_PARENT_FQDN"] != "parent.example.org" ||
				d["ORIGIN_PARENT_NOTIFY_URL"] != "https://notification.example.org" {
				t.Fatalf("new region: mode %q through %q at %q", d["MAIL_MODE"], d["ORIGIN_PARENT_FQDN"], d["ORIGIN_PARENT_NOTIFY_URL"])
			}
		}},
		{name: "sign-in codes through the parent beside the own mail server", seed: func(t *testing.T, f nrFiles) {
			f.setVar(t, nrSecondary, "MAIL_MODE", "local", false)
			f.setVar(t, nrSecondary, "ORIGIN_PARENT_FQDN", "parent.example.org", false)
			f.setVar(t, nrSecondary, "ORIGIN_PARENT_NOTIFY_URL", "https://notification.example.org", false)
		}, check: func(t *testing.T, w *fake.Writer) {
			d := nrData(t, w, nrNewPaths(nrNew)[0])
			if d["MAIL_MODE"] != "local" || d["ORIGIN_PARENT_FQDN"] != "parent.example.org" || d["ORIGIN_PARENT_NOTIFY_URL"] != "https://notification.example.org" {
				t.Errorf("the new region has MAIL_MODE %v, ORIGIN_PARENT_FQDN %v, ORIGIN_PARENT_NOTIFY_URL %v", d["MAIL_MODE"], d["ORIGIN_PARENT_FQDN"], d["ORIGIN_PARENT_NOTIFY_URL"])
			}
		}},
		{name: "a cloud plug-in's switches are copied", seed: func(t *testing.T, f nrFiles) {
			f.setVar(t, nrSecondary, "HCLOUD_HR_SUSPEND", "true", false)
			f.setVar(t, nrSecondary, "HUAWEI_VPC_ROUTES_ENABLED", "true", false)
		}, check: func(t *testing.T, w *fake.Writer) {
			d := nrData(t, w, nrNewPaths(nrNew)[0])
			for _, k := range []string{"HCLOUD_HR_SUSPEND", "HUAWEI_VPC_ROUTES_ENABLED"} {
				if d[k] != "true" {
					t.Fatalf("new %s %q, want the template's true copied", k, d[k])
				}
			}
		}},
		{name: "no ClusterMesh peers", seed: func(t *testing.T, f nrFiles) {
			for _, r := range []string{nrPrimary, nrSecondary} {
				f.setVar(t, r, peersKey, "", false)
			}
		}, check: func(t *testing.T, w *fake.Writer) {
			if got, held := nrData(t, w, nrNewPaths(nrNew)[0])[peersKey]; !held || got != "" {
				t.Fatalf("new %s %q held %v, want empty", peersKey, got, held)
			}
		}},
		{name: "a region in no peer list", seed: func(t *testing.T, f nrFiles) { f.setVar(t, nrPrimary, peersKey, "", true) }, check: func(t *testing.T, w *fake.Writer) {
			if got, held := nrData(t, w, nrNewPaths(nrNew)[0])[peersKey]; held {
				t.Fatalf("new %s %q, want it left out for the region's first boot", peersKey, got)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := nrSeed(t, nrSecondary)
			if tc.seed != nil {
				tc.seed(t, f)
			}
			w := nrWriter(t, f)
			rec := nrDo(t, nrNewRoute(w, nrReader(cmp.Or(tc.profile, nrShared()), nil)), kkOwner, cmp.Or(tc.body, nrBody))
			if rec.Code != http.StatusAccepted || len(w.Commits()) != 1 {
				t.Fatalf("status %d body %s, %d commits", rec.Code, rec.Body, len(w.Commits()))
			}
			want := cmp.Or(tc.paths, 13)
			if got := w.Commits()[0].Paths; len(got) != want || got[len(got)-1] != nrDir(nrNew)+"kustomization.yaml" {
				t.Fatalf("paths %v, want %d", got, want)
			}
			if tc.check != nil {
				tc.check(t, w)
			}
		})
	}
}

// nrFailRead fails the read of one path as unreachable.
type nrFailRead struct {
	*fake.Writer
	path string
}

func (f nrFailRead) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	if path == f.path {
		return nil, "", gitwrite.ErrUnavailable
	}
	return f.Writer.Read(ctx, s, r, path)
}

// nrFailCommit fails the commit with an error the library does not name.
type nrFailCommit struct{ *fake.Writer }

func (nrFailCommit) Commit(context.Context, gitwrite.Change) (gitwrite.Result, error) {
	return gitwrite.Result{}, errors.New("disk full")
}

// Every refusal answers its status, code and field, and commits nothing.
func TestRegionsAddRefusals(t *testing.T) {
	member := &auth.Claims{Email: "member@example.test", Tier: "member"}
	set := func(region, key, value string) func(*testing.T, nrFiles) {
		return func(t *testing.T, f nrFiles) { f.setVar(t, region, key, value, false) }
	}
	drop := func(region, key string) func(*testing.T, nrFiles) {
		return func(t *testing.T, f nrFiles) { f.setVar(t, region, key, "", true) }
	}
	raw := func(path, content string) func(*testing.T, nrFiles) {
		return func(t *testing.T, f nrFiles) { f[path] = []byte(content) }
	}
	list := func(l string) func(*testing.T, nrFiles) { return func(t *testing.T, f nrFiles) { f.setList(l) } }
	failRead := func(path string) func(*fake.Writer) gitwrite.Writer {
		return func(w *fake.Writer) gitwrite.Writer { return nrFailRead{w, path} }
	}
	noCaps := nrShared()
	noCaps.Spec.Capabilities.MultiRegion = false
	unlisted := nrShared()
	unlisted.Spec.Regions[0].Code = "me-east-2"
	sep := nrList("mct1", "sll1")
	sixth := nrList("mct1", "sll1", "abc1", "def1", "ghi1", "jkl1")
	for _, tc := range []struct {
		name, secondary, body, code, field string
		seed                               func(*testing.T, nrFiles)
		git                                func(*fake.Writer) gitwrite.Writer
		reader                             func(context.Context) (*cloudprofile.Profile, error)
		noReader, anonymous                bool
		claims                             *auth.Claims
		status                             int
	}{
		{name: "no session", anonymous: true, status: 403, code: "forbidden"},
		{name: "member session", claims: member, status: 403, code: "forbidden"},
		{name: "control-plane count", body: `{"code":"dxb1","role":"secondary","workerCount":3,"controlPlaneCount":3}`, status: 400, code: "bad-body", field: "controlPlaneCount"},
		{name: "unknown field", body: `{"code":"dxb1","role":"secondary","workerCount":3,"zone":"a"}`, status: 400, code: "bad-body"},
		{name: "not JSON", body: `code=dxb1`, status: 400, code: "bad-body"},
		{name: "two objects", body: nrBody + `{}`, status: 400, code: "bad-body"},
		{name: "upper-case code", body: `{"code":"DXB1","role":"secondary","workerCount":3}`, status: 400, code: "bad-code", field: "code"},
		{name: "code ends in a hyphen", body: `{"code":"dxb1-","role":"secondary","workerCount":3}`, status: 400, code: "bad-code", field: "code"},
		{name: "code of 33", body: `{"code":"` + strings.Repeat("a", 33) + `","role":"secondary","workerCount":3}`, status: 400, code: "bad-code", field: "code"},
		{name: "code without letters", body: `{"code":"123","role":"secondary","workerCount":3}`, status: 400, code: "bad-code", field: "code"},
		{name: "primary role", body: `{"code":"dxb1","role":"primary","workerCount":3}`, status: 400, code: "bad-role", field: "role"},
		{name: "no role", body: `{"code":"dxb1","workerCount":3}`, status: 400, code: "bad-role", field: "role"},
		{name: "no worker count", body: `{"code":"dxb1","role":"secondary"}`, status: 400, code: "bad-worker-count", field: "workerCount"},
		{name: "negative workers", body: `{"code":"dxb1","role":"secondary","workerCount":-1}`, status: 400, code: "bad-worker-count", field: "workerCount"},
		{name: "51 workers", body: `{"code":"dxb1","role":"secondary","workerCount":51}`, status: 400, code: "bad-worker-count", field: "workerCount"},
		{name: "git not configured", git: func(*fake.Writer) gitwrite.Writer { return nil }, status: 503, code: "git-not-configured"},
		{name: "git unreachable", git: func(w *fake.Writer) gitwrite.Writer { return downWriter{w} }, status: 503, code: "git-unavailable"},
		{name: "no base Workspace", seed: func(t *testing.T, f nrFiles) { delete(f, winPath(nrPrimary)); delete(f, winPath(nrSecondary)) }, status: 409, code: "no-base-workspace"},
		{name: "no base inputs", seed: func(t *testing.T, f nrFiles) { delete(f, inPath(nrSecondary)) }, status: 409, code: "no-inputs"},
		{name: "base inputs without regions", seed: raw(inPath(nrSecondary), string(nrInputs("sovereign-base-inputs", `{"flavor":"s6.large"}`))), status: 409, code: "no-regions"},
		{name: "regions differ per region", seed: raw(inPath(nrSecondary), string(nrInputs("sovereign-base-inputs", `{"regions":`+nrList("mct1")+`}`))), status: 409, code: "per-region-input"},
		{name: "own login not in place", seed: raw(inPath(nrSecondary), string(nrInputs("sovereign-base-inputs", `{"flavor":"s6.large","regions":`+nrEntries+`,"variables":{"SOVEREIGN_CONSUME":"local"}}`))), status: 409, code: "login-not-ready"},
		{name: "base inputs of an earlier release", seed: raw(inPath(nrPrimary), string(nrInputs("sovereign-base-inputs", `{"flavor":"s6.large","regions":`+nrEntries+`,"variables":{"SOVEREIGN_CONSUME":"origin"}}`))), status: 409, code: "login-not-ready"},
		{name: "image without node content", reader: nrReader(nrImage(), nil), status: 409, code: "node-content-too-old"},
		{name: "image of an older node content", reader: nrReader(nrImage(), nil), seed: nrContent("v1.35.10-k3s1-8"), status: 409, code: "node-content-too-old"},
		{name: "image of node content of another form", reader: nrReader(nrImage(), nil), seed: nrContent("latest"), status: 409, code: "node-content-too-old"},
		{name: "regions not a list", seed: list(`"mct1"`), status: 409, code: "bad-document"},
		{name: "regions empty", seed: list(`[]`), status: 409, code: "bad-document"},
		{name: "no profile reader", noReader: true, status: 503, code: "no-profile"},
		{name: "profile unreadable", reader: nrReader(nil, errors.New("no ConfigMap")), status: 503, code: "no-profile"},
		{name: "no profile", reader: nrReader(nil, nil), status: 503, code: "no-profile"},
		{name: "single-region profile", reader: nrReader(noCaps, nil), status: 409, code: "single-region-profile"},
		{name: "mixed cloud regions", seed: list(strings.Replace(sep, `"cloud_region":"me-east-1","availability_zone":"me-east-1b"`, `"cloud_region":"me-east-2","availability_zone":"me-east-1b"`, 1)), status: 409, code: "mixed-cloud-regions"},
		{name: "cloud region not listed", reader: nrReader(unlisted, nil), status: 409, code: "region-not-in-profile"},
		{name: "code not listed", reader: nrReader(nrSeparate(), nil), body: `{"code":"auh1","role":"secondary","workerCount":3}`, status: 400, code: "region-not-in-profile", field: "code"},
		{name: "code taken", body: `{"code":"sll1","role":"secondary","workerCount":3}`, status: 409, code: "region-exists", field: "code"},
		{name: "six regions", seed: list(sixth), status: 409, code: "too-many-regions"},
		{name: "last entry not an object", reader: nrReader(nrSeparate(), nil), seed: list(strings.TrimSuffix(nrList("mct1"), "]") + `,null]`), status: 409, code: "bad-document"},
		{name: "no variables", seed: func(t *testing.T, f nrFiles) { delete(f, kkPath(nrSecondary)) }, status: 409, code: "no-variables"},
		{name: "variables unreachable", git: failRead(kkPath(nrSecondary)), status: 503, code: "git-unavailable"},
		{name: "variables not YAML", seed: raw(kkPath(nrSecondary), "- a\n- b\n"), status: 409, code: "bad-document"},
		{name: "variables a Secret", seed: raw(kkPath(nrSecondary), "apiVersion: v1\nkind: Secret\nmetadata:\n  name: sovereign-variables\ndata:\n  A: b\n"), status: 409, code: "bad-document"},
		{name: "variables number", seed: raw(kkPath(nrSecondary), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sovereign-variables\ndata:\n  A: 1\n"), status: 409, code: "bad-document"},
		{name: "variables without data", seed: raw(kkPath(nrSecondary), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sovereign-variables\n"), status: 409, code: "bad-document"},
		{name: "no kustomization", seed: func(t *testing.T, f nrFiles) { delete(f, nrDir(nrSecondary)+"kustomization.yaml") }, status: 409, code: "no-kustomization"},
		{name: "kustomization unreachable", git: failRead(nrDir(nrPrimary) + "kustomization.yaml"), status: 503, code: "git-unavailable"},
		{name: "kustomization resources not a list", seed: raw(nrDir(nrPrimary)+"kustomization.yaml", "resources: web\n"), status: 409, code: "bad-document"},
		{name: "no unit inputs", seed: func(t *testing.T, f nrFiles) { delete(f, nrDir(nrSecondary)+"unit-web-inputs.yaml") }, status: 409, code: "no-unit-inputs"},
		{name: "unit inputs unreachable", git: failRead(nrDir(nrSecondary) + "unit-web-inputs.yaml"), status: 503, code: "git-unavailable"},
		{name: "unit inputs of another name", seed: raw(nrDir(nrPrimary)+"unit-web-inputs.yaml", string(nrInputs("unit-api-inputs", `{"regions":[]}`))), status: 409, code: "bad-document"},
		{name: "unit inputs not JSON", seed: raw(nrDir(nrPrimary)+"unit-web-inputs.yaml", string(nrInputs("unit-web-inputs", `[1]`))), status: 409, code: "bad-document"},
		{name: "unit regions differ", seed: raw(nrDir(nrPrimary)+"unit-web-inputs.yaml", string(nrInputs("unit-web-inputs", `{"regions":`+nrList("mct1")+`}`))), status: 409, code: "per-unit-input"},
		{name: "two primaries", seed: set(nrSecondary, regionRoleKey, "primary"), status: 409, code: "two-primaries"},
		{name: "no primary", seed: set(nrPrimary, regionRoleKey, "secondary"), status: 409, code: "no-primary"},
		{name: "no secondary", seed: set(nrSecondary, regionRoleKey, "standby"), status: 409, code: "no-secondary"},
		{name: "primary folder without its code", seed: list(strings.Replace(sep, `"mct1"`, `"x"`, 1)), status: 409, code: "unknown-folder-name"},
		{name: "primary folder with its code twice", seed: list(strings.Replace(sep, `"mct1"`, `"-"`, 1)), status: 409, code: "unknown-folder-name"},
		{name: "template of another prefix", seed: list(strings.Replace(sep, `"mct1"`, `"prod"`, 1)), status: 409, code: "unknown-folder-name"},
		{name: "template without a code", secondary: "hw--prod", status: 409, code: "unknown-folder-name"},
		{name: "template of another suffix", secondary: "hw-sll1-dev", status: 409, code: "unknown-folder-name"},
		{name: "template code without letters", secondary: "hw-12-prod", status: 409, code: "unknown-mesh-name"},
		{name: "folder there already", seed: raw(kkPath(nrNew), string(nrDoc(t, nrVars(nrNew, "", "mesh-x", "9")))), status: 409, code: "region-exists", field: "code"},
		{name: "mesh name without the template's tag", seed: set(nrSecondary, meshNameKey, "mesh-other"), status: 409, code: "unknown-mesh-name"},
		{name: "mesh id not a number", seed: set(nrPrimary, meshIDKey, "one"), status: 409, code: "bad-document"},
		{name: "mesh id zero", seed: set(nrPrimary, meshIDKey, "0"), status: 409, code: "bad-document"},
		{name: "mesh id above 255", seed: set(nrPrimary, meshIDKey, "254"), status: 409, code: "mesh-id-taken"},
		{name: "mesh id taken", seed: set(nrSecondary, meshIDKey, "3"), status: 409, code: "mesh-id-taken"},
		{name: "mesh name taken", body: `{"code":"mct2","role":"secondary","workerCount":3}`, status: 409, code: "mesh-name-taken", field: "code"},
		{name: "regions JSON not a list", seed: set(nrPrimary, regionsJSONKey, "{}"), status: 409, code: "bad-document"},
		{name: "regions JSON lists the folder", seed: set(nrPrimary, regionsJSONKey, `[{"cloudRegion":"hw-dxb1-prod"}]`), status: 409, code: "bad-document"},
		{name: "regions JSON last not an object", seed: set(nrPrimary, regionsJSONKey, `[{"cloudRegion":"hw-mct1-prod"},null]`), status: 409, code: "bad-document"},
		{name: "configured regions not a list", seed: set(nrSecondary, configuredRegionsKey, "hw-mct1-prod"), status: 409, code: "bad-document"},
		{name: "configured regions list the folder", seed: set(nrSecondary, configuredRegionsKey, `["hw-dxb1-prod"]`), status: 409, code: "bad-document"},
		{name: "region key names another", seed: set(nrSecondary, "SOVEREIGN_REGION_KEY", nrPrimary), status: 409, code: "bad-document"},
		{name: "no canonical label", seed: drop(nrSecondary, "SOVEREIGN_REGION_CANONICAL_LABEL"), status: 409, code: "bad-document"},
		{name: "region id names another", seed: set(nrSecondary, "SOVEREIGN_REGION_ID", nrPrimary), status: 409, code: "bad-document"},
		{name: "copied key names the region", seed: set(nrSecondary, "SOVEREIGN_TIME_ZONE", nrSecondary), status: 409, code: "unknown-region-key"},
		{name: "key the table does not know", seed: set(nrSecondary, "BACKUP_REGION", "x"), status: 409, code: "unknown-variable-key"},
		{name: "peers not JSON", seed: set(nrPrimary, peersKey, "["), status: 409, code: "bad-document"},
		{name: "peer without a name", seed: set(nrPrimary, peersKey, `[{"port":2379}]`), status: 409, code: "bad-document"},
		{name: "empty local registry", seed: set(nrSecondary, localRegistryKey, ""), status: 409, code: "no-local-registry"},
		{name: "no local registry", seed: drop(nrSecondary, localRegistryKey), status: 409, code: "no-local-registry"},
		{name: "copied file unreachable", git: failRead(nrDir(nrSecondary) + "source-catalog.yaml"), status: 503, code: "git-unavailable"},
		{name: "copied file without metadata", seed: raw(nrDir(nrSecondary)+"bootstrap-kit.yaml", "kind: Kustomization\n"), status: 409, code: "bad-document"},
		{name: "copied file not an object", seed: raw(nrDir(nrSecondary)+"bootstrap-kit.yaml", "- a\n"), status: 409, code: "bad-document"},
		{name: "commit fails", git: func(w *fake.Writer) gitwrite.Writer { return nrFailCommit{w} }, status: 500, code: "git-failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := nrSeed(t, cmp.Or(tc.secondary, nrSecondary))
			if tc.seed != nil {
				tc.seed(t, f)
			}
			w := nrWriter(t, f)
			var g gitwrite.Writer = w
			if tc.git != nil {
				g = tc.git(w)
			}
			reader := tc.reader
			if reader == nil && !tc.noReader {
				reader = nrReader(nrShared(), nil)
			}
			claims := cmp.Or(tc.claims, kkOwner)
			if tc.anonymous {
				claims = nil
			}
			rec := nrDo(t, nrNewRoute(g, reader), claims, cmp.Or(tc.body, nrBody))
			var got map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != tc.status || got["error"] != tc.code || got["field"] != tc.field {
				t.Fatalf("status %d body %s, want %d error %q field %q", rec.Code, rec.Body, tc.status, tc.code, tc.field)
			}
			if c := w.Commits(); len(c) != 0 {
				t.Fatalf("%d commits after a refusal", len(c))
			}
			if _, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, nrNewPaths(nrNew)[4]); !errors.Is(err, gitwrite.ErrNotFound) {
				t.Fatalf("the new folder exists after a refusal: %v", err)
			}
		})
	}
}

// A file another writer changes, or makes in the new folder, between the
// route's read and its commit is not overwritten.
func TestRegionsAddHeadMoved(t *testing.T) {
	for name, path := range map[string]string{"base inputs": inPath(nrPrimary), "new folder": nrNewPaths(nrNew)[0], "unit inputs": nrDir(nrSecondary) + "unit-web-inputs.yaml",
		"variables": kkPath(nrSecondary), "base Workspace": winPath(nrPrimary)} {
		t.Run(name, func(t *testing.T) {
			w := nrWriter(t, nrSeed(t, nrSecondary))
			moved := winMovingWriter{w, path, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: moved\n")}
			rec := nrDo(t, nrNewRoute(moved, nrReader(nrShared(), nil)), kkOwner, nrBody)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"head-moved"`) || len(w.Commits()) != 0 {
				t.Fatalf("status %d body %s, %d commits; want 409 head-moved and no commit", rec.Code, rec.Body, len(w.Commits()))
			}
		})
	}
}

// The new region's ClusterMesh tag is its code without digits and with one
// hyphen between words.
func TestRegionsMeshTag(t *testing.T) {
	for code, want := range map[string]string{"dxb1": "dxb", "eu-west-1": "eu-west", "a1-2b": "a-b", "123": "", "1-a": "a"} {
		if got := meshTag(code); got != want {
			t.Fatalf("meshTag(%q) = %q, want %q", code, got, want)
		}
	}
}

// The table of variables knows exactly the keys of the contract (the C5 schema's properties and the kit
// keys): a key added to either file later fails here until classed, and the route refuses a document holding it.
func TestRegionVariableClasses(t *testing.T) {
	const contracts = "../../../../../../docs/contracts/"
	b, err := os.ReadFile(contracts + "c5-upstream-variables.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(b, &schema); err != nil || len(schema.Properties) == 0 {
		t.Fatalf("schema properties: %v", err)
	}
	kit, err := os.ReadFile(contracts + "c5-kit-keys.txt")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for k := range schema.Properties {
		want[k] = true
	}
	for _, line := range strings.Split(string(kit), "\n") {
		if k := strings.TrimSpace(line); k != "" && !strings.HasPrefix(k, "#") {
			want[k] = true
		}
	}
	for k := range variableClasses {
		if !want[k] {
			t.Errorf("the table classes %s, a key the contract does not hold", k)
		}
	}
	count := map[varClass]int{}
	bySuffix := map[string]int{}
	for k := range want {
		c := classOf(k)
		if c < classCopied || c > classLeftOut {
			t.Errorf("the contract holds %s and the table does not class it", k)
		}
		count[c]++
		if variableClasses[k] == 0 {
			_, rest, _ := strings.Cut(k, "_")
			bySuffix["_"+rest]++
		}
	}
	for suffix := range providerKeyClasses {
		if bySuffix[suffix] == 0 {
			t.Errorf("providerKeyClasses holds %s and no contract key ends with it", suffix)
		}
	}
	for k, c := range map[string]varClass{"HUAWEI_HR_SUSPEND": classCopied, "HCLOUD_HR_SUSPEND": classCopied,
		"HUAWEI_VPC_ROUTES_ENABLED": classCopied, nrLBLocationKey: classComputed,
		"SECONDARY_HR_SUSPEND": classComputed, "A_B_HR_SUSPEND": 0, "_HR_SUSPEND": 0, "HR_SUSPEND": 0,
		// One listener stage for the Sovereign: a region added later comes up at its Sovereign's stage.
		"OPENBAO_LISTENER_STAGE": classCopied,
		// One word for the Sovereign: a region added later asks for no change of its own.
		"DB_PASSWORD_CHANGE": classCopied} {
		if got := classOf(k); got != c {
			t.Errorf("classOf(%s) = %d, want %d", k, got, c)
		}
	}
	for _, k := range []string{"CILIUM_K8S_SERVICE_HOST", "CILIUM_LB_IPAM_CIDRS", "SOVEREIGN_LB_IP", "SOVEREIGN_CONTROL_PLANE_IP",
		"REGION_POD_CIDR", "REGION_CLOUD_ROUTES", "REGION_NODE_AUTOSCALER", "REGION_CLOUD_CONTROLLERS"} {
		if variableClasses[k] != classLeftOut {
			t.Errorf("%s is a region's own, known only when it exists: class %d", k, variableClasses[k])
		}
	}
	for _, k := range ckCountKeys {
		if variableClasses[k] != classComputed {
			t.Errorf("%s is fed by a module line from the number of regions or a region's position: class %d", k, variableClasses[k])
		}
	}
	if count[classCopied] != 125 || count[classComputed] != 45 || count[classLeftOut] != 9 {
		t.Errorf("classes: copied %d, computed %d, left out %d; want 125, 45, 9", count[classCopied], count[classComputed], count[classLeftOut])
	}
	t.Logf("%d keys: copied %d, computed %d, left out %d", len(want), count[classCopied], count[classComputed], count[classLeftOut])
}

// ckCountKeys are the keys a module line feeds from the number of regions or a region's position in their
// list (infra/providers/<cloud>/main.tf and _shared/cloudinit-control-plane.tftpl).
var ckCountKeys = []string{"CILIUM_NATIVE_ROUTING_CIDR", "SOVEREIGN_CNPG_INSTANCES", "CONTINUUM_ENABLED", "CNPG_OPERATORS",
	"SOVEREIGN_PRIMARY_REGION", "SOVEREIGN_REPLICA_REGION", "SOVEREIGN_GITEA_PG_HOST", "SOVEREIGN_HARBOR_PG_HOST",
	"SOVEREIGN_KEYCLOAK_PG_HOST", "CILIUM_MESH_ENABLED", "CILIUM_MESH_AUTH_MODE", regionsJSONKey, configuredRegionsKey,
	"CLOUD_REGION", "OBJECT_STORAGE_ENDPOINT", "OBJECT_STORAGE_REGION"}

// ckName is the folder of the region at index i of a test Sovereign.
func ckName(i int) string { return fmt.Sprintf("hw-r%d-prod", i) }

// ckLocs are the load balancer locations of the second cloud's regions by
// index; sorted they are not in the order of the list.
var ckLocs = []string{"pri", "zz", "mm", "bb", "kk", "cc"}

// ckFirst is the first region's cloud region and object storage, which the first cloud writes in every region
// (local.cloud_region :41, :1405-1406); the second writes the object storage two in every region (:931-932, :1534-1535).
var ckFirst = map[string]string{"CLOUD_REGION": "me-east-1", "OBJECT_STORAGE_ENDPOINT": "https://obs.me-east-1.example.test",
	"OBJECT_STORAGE_REGION": "me-east-1"}

// ckModule is what a module writes in ckCountKeys for the regions names (the first the primary) and their load
// balancer locations locs. The second cloud keys every region but the first "<location>-<index>", takes the first
// key in sorted order as replica (hetzner :889-891 over :552-556), writes no peer, no mesh switch, no CLOUD_REGION.
func ckModule(names, locs []string, shared, second bool) map[string]string {
	n := len(names)
	// CNPG_OPERATORS: the module's value for the three workers of ckAdd.
	m := map[string]string{"SOVEREIGN_PRIMARY_REGION": names[0], "SOVEREIGN_REPLICA_REGION": "", "CNPG_OPERATORS": "2"}
	// pod_supernet: huawei :209, hetzner :102.
	m["CILIUM_NATIVE_ROUTING_CIDR"] = map[bool]string{true: "10.42.0.0/15", false: "10.40.0.0/13"}[n <= 2]
	// huawei :1379-1380, hetzner :916-917.
	m["SOVEREIGN_CNPG_INSTANCES"], m["CONTINUUM_ENABLED"] = "1", "false"
	if n > 1 {
		m["SOVEREIGN_CNPG_INSTANCES"], m["CONTINUUM_ENABLED"] = "2", "true"
	}
	switch {
	case n > 1 && second:
		byKey := map[string]string{}
		var keys []string
		for i := 1; i < n; i++ {
			k := fmt.Sprintf("%s-%d", locs[i], i)
			byKey[k] = names[i]
			keys = append(keys, k)
		}
		sort.Strings(keys)
		m["SOVEREIGN_REPLICA_REGION"] = byKey[keys[0]]
	case n > 1:
		// huawei :1351.
		m["SOVEREIGN_REPLICA_REGION"] = names[1]
	}
	// tftpl:750, :752 and :756.
	for k, own := range map[string]string{"SOVEREIGN_GITEA_PG_HOST": "gitea-pg-rw.gitea.svc.cluster.local",
		"SOVEREIGN_HARBOR_PG_HOST":   "harbor-pg-rw.harbor.svc.cluster.local",
		"SOVEREIGN_KEYCLOAK_PG_HOST": "shared-pg-rw.shared-data.svc.cluster.local"} {
		switch {
		case !shared:
			m[k] = own
		case m["SOVEREIGN_REPLICA_REGION"] == "":
			m[k] = "shared-pg-rw.shared-data.svc.cluster.local"
		default:
			m[k] = "shared-pg-mesh-rw.shared-data.svc.cluster.local"
		}
	}
	// tftpl:686-690, the first cloud's peer list non-empty from the second
	// region on (huawei :2425-2433).
	if !second && n > 1 {
		m["CILIUM_MESH_ENABLED"], m["CILIUM_MESH_AUTH_MODE"] = "true", "cluster"
	}
	var list []string
	for _, name := range names {
		list = append(list, `{"cloudRegion":"`+name+`","workerCount":3}`)
	}
	m[regionsJSONKey] = "[" + strings.Join(list, ",") + "]"
	m[configuredRegionsKey] = `["` + strings.Join(names, `","`) + `"]`
	maps.Copy(m, ckFirst)
	if second {
		delete(m, "CLOUD_REGION")
	}
	return m
}

// ckDocs are the sovereign-variables of a Sovereign of k regions as the module writes them. The template, the
// second, holds other values of the first region's keys, so that only the primary's can come through.
func ckDocs(t *testing.T, k int, shared, second bool) []*varsDoc {
	t.Helper()
	names := make([]string, k)
	for i := range names {
		names[i] = ckName(i)
	}
	docs := make([]*varsDoc, k)
	for i, name := range names {
		data := ckModule(names, ckLocs[:k], shared, second)
		maps.Copy(data, map[string]string{"SOVEREIGN_REGION_KEY": name, "SOVEREIGN_REGION_CANONICAL_LABEL": name,
			"SOVEREIGN_REGION_ID": name, regionRoleKey: map[bool]string{true: "primary", false: "secondary"}[i == 0],
			meshNameKey: fmt.Sprintf("mesh-r%d", i), meshIDKey: fmt.Sprint(i + 1), localRegistryKey: nrRegistry,
			"REGISTRY_HOST": "harbor.origin.example.test", "SOVEREIGN_ENABLE_SHARED_PG": fmt.Sprint(shared), peersKey: ""})
		for key := range ckFirst {
			if _, held := data[key]; held && i > 0 {
				data[key] = "stale"
			}
		}
		if second {
			data[nrLBLocationKey] = ckLocs[i]
		} else {
			var peers []string
			for j := 0; j < k; j++ {
				if j != i {
					peers = append(peers, fmt.Sprintf(`{"ips":["203.0.113.%d"],"name":"mesh-r%d","port":2379}`, j+1, j))
				}
			}
			data[peersKey] = "[" + strings.Join(peers, ",") + "]"
		}
		doc, vars, err := readVariablesDoc(nrDoc(t, data))
		if err != nil {
			t.Fatal(err)
		}
		docs[i] = &varsDoc{region: name, path: nrDir(name) + VariablesFile, doc: doc, data: vars}
	}
	return docs
}

func asAny(m map[string]string) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ckAdd adds a region to the Sovereign docs, n regions with it, and returns
// the new region's variables.
func ckAdd(t *testing.T, docs []*varsDoc, n int, loc string) (map[string]interface{}, *refusal) {
	t.Helper()
	id := ckName(n - 1)
	for _, d := range docs {
		if err := appendRegionLists(d, id, 3); err != nil {
			t.Fatal(err)
		}
	}
	out, ref := newVariables(docs[0], docs[1], docs, newRegion{id: id, role: "secondary", cloudRegion: loc,
		meshName: fmt.Sprintf("mesh-r%d", n-1), meshID: fmt.Sprint(n), count: n, workers: 3}, "c1")
	if ref != nil {
		return nil, ref
	}
	_, data, err := readVariablesDoc(out)
	if err != nil {
		t.Fatal(err)
	}
	return data, nil
}

// CTL-827: the database operator's replicas follow the new region's own machines, not the template region's; a
// Sovereign without the key gets none.
func TestRegionOperatorReplicas(t *testing.T) {
	const key = "CNPG_OPERATORS"
	for _, c := range []struct {
		held    bool
		workers int
		want    string
	}{{true, 0, "1"}, {true, 1, "1"}, {true, 2, "2"}, {true, 3, "2"}, {false, 3, ""}} {
		docs := ckDocs(t, 2, true, false)
		// The opposite of what the new region needs, so a copy is seen.
		docs[1].data[key] = map[string]string{"1": "2", "2": "1"}[c.want]
		if !c.held {
			delete(docs[1].data, key)
		}
		id := ckName(2)
		for _, d := range docs {
			if err := appendRegionLists(d, id, c.workers); err != nil {
				t.Fatal(err)
			}
		}
		out, ref := newVariables(docs[0], docs[1], docs, newRegion{id: id, role: "secondary", cloudRegion: "me-east-1",
			meshName: "mesh-r2", meshID: "3", count: 3, workers: c.workers}, "c1")
		if ref != nil {
			t.Fatalf("refused %d %s: %s", ref.status, ref.code, ref.detail)
		}
		_, data, err := readVariablesDoc(out)
		if err != nil {
			t.Fatal(err)
		}
		if got, held := data[key]; held != c.held || held && got != c.want {
			t.Errorf("template holds the key %t, %d workers: %v (held %t), want %q", c.held, c.workers, got, held, c.want)
		}
	}
}

// Every key in ckCountKeys is the module's value for the regions after the addition, on both clouds, for 3, 4
// and 6 regions; the running regions' value is not copied.
func TestRegionCountKeys(t *testing.T) {
	for _, c := range []struct {
		name, loc      string
		n, replica     int
		shared, second bool
	}{
		{"first cloud, 3 regions, shared database", "me-east-1", 3, 1, true, false},
		{"first cloud, 4 regions, own databases", "me-east-1", 4, 1, false, false},
		{"first cloud, 6 regions, shared database", "me-east-1", 6, 1, true, false},
		{"second cloud, third region: the wide pod range over the template's narrow one, the new region the replica", "nn", 3, 2, true, true},
		{"second cloud, 4 regions, own databases, the third region the replica", "zzz", 4, 2, false, true},
		{"second cloud, 6 regions, shared database", "aaa", 6, 5, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			docs := ckDocs(t, c.n-1, c.shared, c.second)
			seeded := docs[1].str("CILIUM_NATIVE_ROUTING_CIDR")
			got, ref := ckAdd(t, docs, c.n, c.loc)
			if ref != nil {
				t.Fatalf("refused %d %s: %s", ref.status, ref.code, ref.detail)
			}
			if c.n == 3 && (seeded != "10.42.0.0/15" || got["CILIUM_NATIVE_ROUTING_CIDR"] != "10.40.0.0/13") {
				t.Errorf("third region: template %s, new region %v; want 10.42.0.0/15 and 10.40.0.0/13", seeded, got["CILIUM_NATIVE_ROUTING_CIDR"])
			}
			if got["SOVEREIGN_REPLICA_REGION"] != ckName(c.replica) {
				t.Errorf("replica %v, want %s", got["SOVEREIGN_REPLICA_REGION"], ckName(c.replica))
			}
			names := make([]string, c.n)
			for i := range names {
				names[i] = ckName(i)
			}
			want := ckModule(names, append(append([]string{}, ckLocs[:c.n-1]...), c.loc), c.shared, c.second)
			// Every region but the first has a registry, and its database, of its own.
			want["SOVEREIGN_HARBOR_PG_HOST"] = "harbor-pg-rw.harbor.svc.cluster.local"
			for _, k := range ckCountKeys {
				w, wok := want[k]
				g, gok := got[k]
				if wok != gok || gok && g != w {
					t.Errorf("%s = %v (held %t), want %q (held %t)", k, g, gok, w, wok)
				}
			}
		})
	}
	t.Run("a region whose load balancer location no document gives", func(t *testing.T) {
		docs := ckDocs(t, 3, true, true)
		delete(docs[2].data, nrLBLocationKey)
		_, ref := ckAdd(t, docs, 4, "zzz")
		if ref == nil || ref.status != http.StatusConflict || ref.code != "bad-document" || !strings.Contains(ref.detail, ckName(2)) {
			t.Fatalf("refusal %+v, want 409 bad-document naming %s", ref, ckName(2))
		}
	})
	t.Run("the table decides: a computed key classed copied keeps the template's value", func(t *testing.T) {
		keys := []string{meshNameKey, meshIDKey, "REGISTRY_HOST", "CILIUM_NATIVE_ROUTING_CIDR"}
		for _, k := range keys {
			c := variableClasses[k]
			variableClasses[k] = classCopied
			t.Cleanup(func() { variableClasses[k] = c })
		}
		docs := ckDocs(t, 2, true, false)
		want := map[string]string{}
		for _, k := range keys {
			want[k] = docs[1].str(k)
		}
		got, ref := ckAdd(t, docs, 3, "me-east-1")
		if ref != nil {
			t.Fatalf("refused %d %s: %s", ref.status, ref.code, ref.detail)
		}
		for _, k := range keys {
			if got[k] != want[k] {
				t.Errorf("%s = %v, want the template's %q", k, got[k], want[k])
			}
		}
	})
	t.Run("an added region has its own registry, filled from the writer region's, whatever the others have", func(t *testing.T) {
		for name, seed := range map[string]map[string]string{
			"a registry per region": {registryPerRegionKey: "true", "SOVEREIGN_HARBOR_PG_OWN_CLUSTER": "true",
				"SOVEREIGN_HARBOR_PG_SECRET": "harbor-region-database-secret", "SOVEREIGN_REGISTRY_STORAGE_PATH": "regions/" + ckName(1)},
			"a template with the first region's keys": {registryPerRegionKey: "true", "SOVEREIGN_HARBOR_PG_OWN_CLUSTER": "false"},
			"one registry for all":                    {"SOVEREIGN_HARBOR_PG_OWN_CLUSTER": "false", "RELEASE_SYNC_SCHEDULE": "0 */6 * * *"},
			"a template that was added itself": {"SOVEREIGN_REGISTRY_FILL": "true", "RELEASE_SYNC_DNS_POLICY": "Default",
				"SOVEREIGN_REGISTRY_STORAGE_PATH": "regions/" + ckName(1)},
		} {
			docs := ckDocs(t, 2, true, false)
			maps.Copy(docs[1].data, asAny(seed))
			got, ref := ckAdd(t, docs, 3, "me-east-1")
			if ref != nil {
				t.Fatalf("%s: refused %d %s: %s", name, ref.status, ref.code, ref.detail)
			}
			for k, want := range nrFill(ckName(2)) {
				if got[k] != want {
					t.Errorf("%s: %s = %v, want %v", name, k, got[k], want)
				}
			}
		}
	})
	t.Run("a region added later comes up at its Sovereign's listener stage", func(t *testing.T) {
		docs := ckDocs(t, 2, true, false)
		for _, d := range docs {
			d.data["OPENBAO_LISTENER_STAGE"] = "tls"
		}
		got, ref := ckAdd(t, docs, 3, "me-east-1")
		if ref != nil {
			t.Fatalf("refused %d %s: %s", ref.status, ref.code, ref.detail)
		}
		if got["OPENBAO_LISTENER_STAGE"] != "tls" {
			t.Errorf("OPENBAO_LISTENER_STAGE = %v (held %t), want the Sovereign's tls: the new region would come up at the kit's both-clients-plain",
				got["OPENBAO_LISTENER_STAGE"], got["OPENBAO_LISTENER_STAGE"] != nil)
		}
	})
}
