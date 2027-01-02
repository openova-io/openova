package seedrepo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"sigs.k8s.io/yaml"
)

const (
	fqdn = "t1.example.invalid"
	root = "clusters/" + fqdn + "/regions/region-a/platform/root/"
)

var repo = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions"}

// fakeCluster holds objects by "<kind>/<name>"; err is returned by every Get.
type fakeCluster struct {
	objects map[string]map[string]interface{}
	err     error
}

func (f *fakeCluster) Get(_ context.Context, _, kind, _, name string) (map[string]interface{}, error) {
	return f.objects[kind+"/"+name], f.err
}

// newCluster returns the ConfigMap and two root Kustomizations as the API
// server returns them, with status and server-written metadata.
func newCluster() *fakeCluster {
	meta := func(name string) map[string]interface{} {
		return map[string]interface{}{"name": name, "namespace": "flux-system", "uid": "u-1", "resourceVersion": "7",
			"generation": int64(2), "finalizers": []interface{}{"finalizers.fluxcd.io"},
			"managedFields": []interface{}{map[string]interface{}{"manager": "kubectl"}},
			"labels":        map[string]interface{}{"kustomize.toolkit.fluxcd.io/name": "sovereign-root", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"},
			"annotations":   map[string]interface{}{"kubectl.kubernetes.io/last-applied-configuration": "{}", "kustomize.toolkit.fluxcd.io/ssa": "IfNotPresent", "catalyst.openova.io/wiring-requested": "0123456789abcdef"}}
	}
	ks := func(name string) map[string]interface{} {
		return map[string]interface{}{"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization", "metadata": meta(name),
			"spec":   map[string]interface{}{"path": "./clusters/_template/" + name, "prune": true, "postBuild": map[string]interface{}{}},
			"status": map[string]interface{}{"lastAppliedRevision": "main@sha1:abc"}}
	}
	return &fakeCluster{objects: map[string]map[string]interface{}{
		"ConfigMap/sovereign-variables": {"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta("sovereign-variables"),
			"data": map[string]interface{}{"SOVEREIGN_FQDN": fqdn, "SOVEREIGN_REGION_KEY": "a", "PROVIDER": "huawei"}},
		"Kustomization/bootstrap-kit": ks("bootstrap-kit"),
		"Kustomization/sovereign-tls": ks("sovereign-tls"),
		"OCIRepository/catalog": {"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository", "metadata": meta("catalog"),
			"spec": map[string]interface{}{"url": "oci://ghcr.io/openova-io/release/catalyst-kit", "ref": map[string]interface{}{"tag": "2.2.0"},
				"verify": map[string]interface{}{"provider": "cosign", "secretRef": map[string]interface{}{"name": "release-signing-key"}}},
			"status": map[string]interface{}{"artifact": map[string]interface{}{"revision": "2.2.0@sha256:abc"}}},
	}}
}

func seed(c Cluster, w *fake.Writer) ([]string, error) {
	return Seed(context.Background(), c, func(string) (gitwrite.Writer, error) { return w, nil }, "region-a", repo)
}

func read(t *testing.T, w *fake.Writer, name string) string {
	b, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{"region-a"}), repo, root+name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

// TestSeedRepoWritesOnceThenNoop: the first run writes the root in one
// commit, without server-written fields; the second run commits nothing.
func TestSeedRepoWritesOnceThenNoop(t *testing.T) {
	w := fake.New()
	defer w.Close()
	c := newCluster()
	evidence, err := seed(c, w)
	commits := w.Commits()
	if err != nil || len(commits) != 1 || len(evidence) != 6 || evidence[0] != "commit "+commits[0].SHA {
		t.Fatalf("first run: error %v, %d commits, evidence %q", err, len(commits), evidence)
	}
	if got := strings.Join(commits[0].Paths, " "); got != root+"sovereign-variables.yaml "+root+"source-catalog.yaml "+root+"bootstrap-kit.yaml "+
		root+"sovereign-tls.yaml "+root+"kustomization.yaml" {
		t.Fatalf("paths %s", got)
	}
	v, k := read(t, w, "sovereign-variables.yaml"), read(t, w, "bootstrap-kit.yaml")
	for _, s := range []string{"kind: ConfigMap", "SOVEREIGN_FQDN: " + fqdn, "kustomize.toolkit.fluxcd.io/substitute: disabled",
		"app.kubernetes.io/managed-by: flux", "catalyst.openova.io/change-id: "} {
		if !strings.Contains(v, s) {
			t.Fatalf("sovereign-variables.yaml lacks %q:\n%s", s, v)
		}
	}
	for _, s := range []string{"status", "uid", "resourceVersion", "generation", "finalizers", "managedFields", "last-applied",
		"kustomize.toolkit.fluxcd.io/ssa", "kustomize.toolkit.fluxcd.io/name", "wiring-requested"} {
		if strings.Contains(v+k, s) || !strings.HasSuffix(k, "path: ./clusters/_template/bootstrap-kit\n  postBuild: {}\n  prune: true\n") {
			t.Fatalf("a committed object holds %q or lost its spec:\n%s\n%s", s, v, k)
		}
	}
	if got := read(t, w, "kustomization.yaml"); got != "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"+
		"resources:\n- sovereign-variables.yaml\n- source-catalog.yaml\n- bootstrap-kit.yaml\n- sovereign-tls.yaml\n" {
		t.Fatalf("kustomization.yaml:\n%s", got)
	}
	if cat := read(t, w, "source-catalog.yaml"); !strings.Contains(cat, "kind: OCIRepository") || !strings.Contains(cat, "provider: cosign") || strings.Contains(cat, "status") || strings.Contains(cat, "uid") {
		t.Fatalf("source-catalog.yaml:\n%s", cat)
	}
	evidence, err = seed(c, w)
	if err != nil || len(w.Commits()) != 1 || len(evidence) != 1 || !strings.HasPrefix(evidence[0], "seeded already: "+root+"kustomization.yaml is blob ") {
		t.Fatalf("second run: error %v, %d commits, evidence %q", err, len(w.Commits()), evidence)
	}
}

// TestSeedRepoNeverOverwritesNewerCommit: a file changed in Git after the
// seed keeps its content, although the cluster's copy now differs.
func TestSeedRepoNeverOverwritesNewerCommit(t *testing.T) {
	w := fake.New()
	defer w.Close()
	c := newCluster()
	if _, err := seed(c, w); err != nil {
		t.Fatal(err)
	}
	newer := "apiVersion: v1\nkind: ConfigMap\ndata:\n  PROVIDER: newer\n"
	w.Put(repo, root+"sovereign-variables.yaml", []byte(newer))
	c.objects["ConfigMap/sovereign-variables"]["data"].(map[string]interface{})["PROVIDER"] = "changed"
	if _, err := seed(c, w); err != nil || len(w.Commits()) != 1 || read(t, w, "sovereign-variables.yaml") != newer {
		t.Fatalf("second run: error %v, %d commits, sovereign-variables.yaml %q", err, len(w.Commits()), read(t, w, "sovereign-variables.yaml"))
	}
}

// inlineValue is the value of every refused inline key: no error may print it.
const inlineValue = "value-never-printed"

// setInline sets the inline postBuild.substitute of a root Kustomization.
func setInline(c *fakeCluster, name string, substitute interface{}) {
	c.objects["Kustomization/"+name]["spec"].(map[string]interface{})["postBuild"] = map[string]interface{}{
		"substituteFrom": []interface{}{map[string]interface{}{"kind": "ConfigMap", "name": "sovereign-variables"}}, "substitute": substitute}
}

// TestSeedRepoRefusals: each refusal commits nothing and names its cause.
func TestSeedRepoRefusals(t *testing.T) {
	data := func(c *fakeCluster) map[string]interface{} {
		return c.objects["ConfigMap/sovereign-variables"]["data"].(map[string]interface{})
	}
	for want, change := range map[string]func(*fakeCluster, *fake.Writer){
		"the inline substitute key DNS_API_TOKEN of Kustomization flux-system/sovereign-tls names a secret value": func(c *fakeCluster, _ *fake.Writer) {
			setInline(c, "sovereign-tls", map[string]interface{}{"CILIUM_MESH_ENABLED": "true", "DNS_API_TOKEN": inlineValue})
		},
		"the inline substitute key SITE_TUNNEL_JSON of Kustomization flux-system/bootstrap-kit is not a string": func(c *fakeCluster, _ *fake.Writer) {
			setInline(c, "bootstrap-kit", map[string]interface{}{"SITE_TUNNEL_JSON": []interface{}{inlineValue}})
		},
		"the inline postBuild.substitute of Kustomization flux-system/bootstrap-kit is not a map": func(c *fakeCluster, _ *fake.Writer) {
			setInline(c, "bootstrap-kit", inlineValue)
		},
		"the key POWERDNS_API_KEY of ConfigMap":         func(c *fakeCluster, _ *fake.Writer) { data(c)["POWERDNS_API_KEY"] = "x" },
		"does not exist or has no value SOVEREIGN_FQDN": func(c *fakeCluster, _ *fake.Writer) { delete(data(c), "SOVEREIGN_FQDN") },
		root + " holds " + root + "stray.yaml but no kustomization.yaml": func(_ *fakeCluster, w *fake.Writer) {
			w.Put(repo, root+"stray.yaml", []byte("a: b\n"))
		},
		"transient: refused": func(c *fakeCluster, _ *fake.Writer) { c.err = ops.Transient(errors.New("refused")) },
		"RINGS_DISABLED_JSON is not a JSON list of ring names": func(c *fakeCluster, _ *fake.Writer) { data(c)["RINGS_DISABLED_JSON"] = "ai" },
		`ring "foundation" is required`:                        func(c *fakeCluster, _ *fake.Writer) { data(c)["RINGS_DISABLED_JSON"] = `["foundation"]` },
	} {
		w := fake.New()
		c := newCluster()
		change(c, w)
		_, err := seed(c, w)
		if err == nil || !strings.Contains(err.Error(), want) || len(w.Commits()) != 0 {
			t.Errorf("error %v, %d commits; want an error with %q and none", err, len(w.Commits()), want)
		}
		if err != nil && strings.Contains(err.Error(), inlineValue) {
			t.Errorf("the error prints the value it refuses: %v", err)
		}
		w.Close()
	}
}

// TestSeedRepoRingPatches (SOV-765, SOV-153): the committed bootstrap-kit
// carries one delete patch for the rings the ConfigMap's RINGS_DISABLED_JSON
// lists, keeps a patch that is not a ring's, drops a ring patch of the old form
// one patch per ring, and leaves the object read from the cluster unchanged.
func TestSeedRepoRingPatches(t *testing.T) {
	w := fake.New()
	defer w.Close()
	c := newCluster()
	c.objects["ConfigMap/sovereign-variables"]["data"].(map[string]interface{})["RINGS_DISABLED_JSON"] = `["commerce","ai"]`
	other := map[string]interface{}{"target": map[string]interface{}{"kind": "HelmRelease", "name": "bp-x"}, "patch": "keep-me"}
	stale := map[string]interface{}{"target": map[string]interface{}{"kind": "HelmRelease", "labelSelector": "catalyst.openova.io/ring=access"},
		"patch": "$patch: delete\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: any\n"}
	c.objects["Kustomization/bootstrap-kit"]["spec"].(map[string]interface{})["patches"] = []interface{}{other, stale}
	if _, err := seed(c, w); err != nil {
		t.Fatal(err)
	}
	k := read(t, w, "bootstrap-kit.yaml")
	del := "      $patch: delete\n      apiVersion: helm.toolkit.fluxcd.io/v2\n      kind: HelmRelease\n      metadata:\n        name: any\n"
	want := "  patches:\n  - patch: keep-me\n    target:\n      kind: HelmRelease\n      name: bp-x\n" +
		"  - patch: |\n" + del + "    target:\n      kind: HelmRelease\n      labelSelector: catalyst.openova.io/ring in (ai,commerce)\n"
	if !strings.Contains(k, want) || strings.Contains(k, "ring=") || strings.Count(k, "$patch: delete") != 1 {
		t.Fatalf("bootstrap-kit.yaml:\n%s\nwant it to hold:\n%s", k, want)
	}
	if got := c.objects["Kustomization/bootstrap-kit"]["spec"].(map[string]interface{})["patches"].([]interface{}); len(got) != 2 {
		t.Fatalf("the cluster's object was changed: %v", got)
	}
}

// TestAPIServerGet: the reader's path, its token, and how it reports an
// absent object, a refusal and a server that fails.
func TestAPIServerGet(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "Bearer tok":
			rw.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/api/v1/namespaces/flux-system/configmaps/sovereign-variables":
			_, _ = rw.Write([]byte(`{"kind":"ConfigMap","metadata":{"generation":1000000}}`))
		case r.URL.Path == "/apis/kustomize.toolkit.fluxcd.io/v1/namespaces/flux-system/kustomizations/broken":
			rw.WriteHeader(http.StatusBadGateway)
		default:
			rw.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	a := &apiServer{base: srv.URL, token: "tok", client: srv.Client()}
	ctx := context.Background()
	if obj, err := a.Get(ctx, "v1", "ConfigMap", "flux-system", "sovereign-variables"); err != nil || obj["kind"] != "ConfigMap" ||
		fmt.Sprint(obj["metadata"].(map[string]interface{})["generation"]) != "1000000" {
		t.Fatalf("ConfigMap: %v %v", obj, err)
	}
	if obj, err := a.Get(ctx, "kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-system", "absent"); err != nil || obj != nil {
		t.Fatalf("absent: %v %v", obj, err)
	}
	if _, err := a.Get(ctx, "kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-system", "broken"); !errors.Is(err, ops.ErrTransient) {
		t.Fatalf("HTTP 502 is not transient: %v", err)
	}
	a.token = "wrong"
	if _, err := a.Get(ctx, "v1", "ConfigMap", "flux-system", "sovereign-variables"); err == nil || errors.Is(err, ops.ErrTransient) {
		t.Fatalf("HTTP 401 is transient or no error: %v", err)
	}
}

// TestRule5MatchesUpstream: the copy of rule 5 in this package equals the
// one of core/controllers/pkg/upstream, which the module does not import.
func TestRule5MatchesUpstream(t *testing.T) {
	src, err := os.ReadFile(filepath.Clean("../../../../controllers/pkg/upstream/upstream.go"))
	if err != nil {
		t.Fatal(err)
	}
	quoted := func(names []string) string {
		q := make([]string, len(names))
		for i, n := range names {
			q[i] = fmt.Sprintf("%q", n)
		}
		return strings.Join(q, ", ")
	}
	for _, line := range []string{
		"var SecretNameExceptions = []string{" + quoted(secretNameExceptions) + "}",
		"var secretSuffixes = []string{" + quoted(secretSuffixes) + "}",
	} {
		if strings.Count(string(src), "\n"+line+"\n") != 1 {
			t.Errorf("core/controllers/pkg/upstream/upstream.go has no line %s", line)
		}
	}
	if !namesSecret("POWERDNS_API_KEY") || !namesSecret("A_TOKEN") || namesSecret("SOVEREIGN_REGION_KEY") || namesSecret("SOVEREIGN_FQDN") {
		t.Error("namesSecret does not apply rule 5")
	}
}

// TestSeedRepoRegionWithoutTheKitArtifact: a region whose first boot predates
// the kit artifact has no catalog; its root is committed without one.
func TestSeedRepoRegionWithoutTheKitArtifact(t *testing.T) {
	w := fake.New()
	defer w.Close()
	c := newCluster()
	delete(c.objects, "OCIRepository/catalog")
	if _, err := seed(c, w); err != nil || len(w.Commits()) != 1 || strings.Contains(strings.Join(w.Commits()[0].Paths, " "), "catalog") {
		t.Fatalf("error %v, commits %v", err, w.Commits())
	}
}

// TestSeedRegionsKeepsTheInlineSubstitutes: the parent writes the site tunnel,
// the mesh, the database pair and the follower's database hosts inline into the
// root Kustomizations of a paired region. Each Kustomization is committed with
// its own inline map and its substituteFrom unchanged, the two Kustomizations
// of one region may differ, and no inline value moves into sovereign-variables.
func TestSeedRegionsKeepsTheInlineSubstitutes(t *testing.T) {
	inline := func(region, kustomization string) map[string]interface{} {
		peer := map[string]string{"region-a": "mesh-b", "region-b": "mesh-a"}[region]
		m := map[string]interface{}{"CILIUM_MESH_ENABLED": "true", "CILIUM_MESH_AUTH_MODE": "cluster",
			"CILIUM_MESH_PEERS_JSON": `[{"name":"` + peer + `","port":2379,"ips":["192.0.2.10"]}]`}
		if kustomization == "sovereign-tls" {
			return m
		}
		m["SITE_TUNNEL_ENABLED"] = "true"
		m["SITE_TUNNEL_JSON"] = `[{"listenPort":51820,"peers":[{"name":"` + peer + `","publicKey":"cHVibGlj","keepalive":25}]}]`
		m["SOVEREIGN_ENABLE_CNPG_PAIR"] = "true"
		m["SOVEREIGN_PEER_CLUSTERMESH_NAMES"] = peer
		if region == "region-b" {
			m["SOVEREIGN_GITEA_PG_HOST"] = "shared-pg-mesh-rw.example.invalid"
		}
		return m
	}
	clusters := map[string]*fakeCluster{"region-a": regionCluster("a", "region-a"), "region-b": regionCluster("b", "region-b")}
	for region, c := range clusters {
		for _, name := range []string{"bootstrap-kit", "sovereign-tls"} {
			setInline(c, name, inline(region, name))
		}
	}
	w := fake.New()
	defer w.Close()
	if _, err := seedRegions(clusters["region-a"], []Peer{{Key: "b", Cluster: clusters["region-b"]}}, w, "region-b"); err != nil {
		t.Fatal(err)
	}
	if n := len(w.Commits()); n != 1 {
		t.Fatalf("%d commits, want both regions in one", n)
	}
	for region := range clusters {
		committed := func(name string) map[string]interface{} {
			b, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{region}), repo,
				"clusters/"+fqdn+"/regions/"+region+"/platform/root/"+name+".yaml")
			if err != nil {
				t.Fatalf("%s: read %s: %v", region, name, err)
			}
			var obj map[string]interface{}
			if err := yaml.Unmarshal(b, &obj); err != nil {
				t.Fatalf("%s: %s: %v", region, name, err)
			}
			return obj
		}
		for _, name := range []string{"bootstrap-kit", "sovereign-tls"} {
			want := map[string]interface{}{"substitute": inline(region, name),
				"substituteFrom": []interface{}{map[string]interface{}{"kind": "ConfigMap", "name": "sovereign-variables"}}}
			if got := committed(name)["spec"].(map[string]interface{})["postBuild"]; !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %s has postBuild %v, want %v", region, name, got, want)
			}
		}
		data := committed("sovereign-variables")["data"].(map[string]interface{})
		for k := range inline(region, "bootstrap-kit") {
			if _, moved := data[k]; moved {
				t.Errorf("%s: the inline key %s moved into sovereign-variables", region, k)
			}
		}
	}
}

// TestSeedRegionsWaitsForTheSiteTunnel: the parent writes the site tunnel in
// passes, the first with no peer, and the mesh keys only when the tunnel
// answers in both directions. Until bootstrap-kit carries the mesh key the run
// is transient and commits nothing, not even the region that is finished: Git
// would keep putting the unfinished tunnel back. The next run then seeds the
// finished values.
func TestSeedRegionsWaitsForTheSiteTunnel(t *testing.T) {
	const finished = `[{"listenPort":51820,"peers":[{"name":"mesh-a","publicKey":"cHVibGlj"}]}]`
	kit := func(tunnel string) map[string]interface{} {
		return map[string]interface{}{"SITE_TUNNEL_ENABLED": "true", "SITE_TUNNEL_JSON": tunnel}
	}
	done := func() map[string]interface{} {
		m := kit(finished)
		m["CILIUM_MESH_PEERS_JSON"] = `[{"name":"mesh-a","port":2379,"ips":["192.0.2.10"]}]`
		return m
	}
	for name, unfinished := range map[string]map[string]interface{}{
		"no peer yet":                     kit(`[{"listenPort":51820,"peers":[]}]`),
		"a peer that does not answer yet": kit(finished),
	} {
		t.Run(name, func(t *testing.T) {
			w := fake.New()
			defer w.Close()
			a, b := regionCluster("a", "region-a"), regionCluster("b", "region-b")
			setInline(a, "bootstrap-kit", done())
			setInline(b, "bootstrap-kit", unfinished)
			peers := []Peer{{Key: "b", Cluster: b}}
			_, err := seedRegions(a, peers, w, "region-b")
			if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "the site tunnel of region region-b is not finished") {
				t.Errorf("error = %v, want a transient one (exit 75, the Job retries) naming region-b", err)
			}
			if n := len(w.Commits()); n != 0 {
				t.Fatalf("%d commits with an unfinished tunnel, want none", n)
			}
			setInline(b, "bootstrap-kit", done())
			if _, err := seedRegions(a, peers, w, "region-b"); err != nil || len(w.Commits()) != 1 {
				t.Fatalf("finished tunnel: error %v, %d commits, want one", err, len(w.Commits()))
			}
			file, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{"region-b"}), repo,
				"clusters/"+fqdn+"/regions/region-b/platform/root/bootstrap-kit.yaml")
			if err != nil || !strings.Contains(string(file), "publicKey") {
				t.Fatalf("region-b: error %v, committed bootstrap-kit.yaml without the peer:\n%s", err, file)
			}
		})
	}
}

// wire gives the cluster the ConfigMap sovereign-wiring as the parent writes it.
func wire(c *fakeCluster, data map[string]interface{}) {
	c.objects["ConfigMap/sovereign-wiring"] = map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "sovereign-wiring", "namespace": "flux-system", "uid": "u-2", "resourceVersion": "9"},
		"data":     data, "binaryData": map[string]interface{}{"x": "AA=="}}
}

// rootFile is one committed file of the root of region.
func rootFile(t *testing.T, w *fake.Writer, region, name string) string {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{region}), repo,
		"clusters/"+fqdn+"/regions/"+region+"/platform/root/"+name)
	if err != nil {
		t.Fatalf("%s: read %s: %v", region, name, err)
	}
	return string(b)
}

// finishedWiring is the wiring of a region whose site tunnel answers both ways.
func finishedWiring(peer string) map[string]interface{} {
	return map[string]interface{}{"SITE_TUNNEL_ENABLED": "true",
		"SITE_TUNNEL_JSON":                 `[{"listenPort":51820,"peers":[{"name":"` + peer + `","publicKey":"cHVibGlj"}]}]`,
		"CILIUM_MESH_ENABLED":              "true",
		"CILIUM_MESH_PEERS_JSON":           `[{"name":"` + peer + `","port":2379,"ips":["192.0.2.10"]}]`,
		"SOVEREIGN_PEER_CLUSTERMESH_NAMES": peer}
}

// TestSeedRegionsCarriesTheWiring: each region's root carries that region's own
// sovereign-wiring.yaml, cleaned like sovereign-variables.yaml, listed in its
// kustomization.yaml and in the one commit of the seed.
func TestSeedRegionsCarriesTheWiring(t *testing.T) {
	w := fake.New()
	defer w.Close()
	a, b := regionCluster("a", "region-a"), regionCluster("b", "region-b")
	want := map[string]map[string]interface{}{"region-a": finishedWiring("mesh-b"), "region-b": finishedWiring("mesh-a")}
	wire(a, want["region-a"])
	wire(b, want["region-b"])
	if _, err := seedRegions(a, []Peer{{Key: "b", Cluster: b}}, w, "region-b"); err != nil || len(w.Commits()) != 1 {
		t.Fatalf("error %v, %d commits, want both regions in one", err, len(w.Commits()))
	}
	for region, data := range want {
		if list := regionRoot(t, w, region); !strings.Contains(list, "- sovereign-variables.yaml\n- sovereign-wiring.yaml\n") {
			t.Errorf("%s: kustomization.yaml does not list the wiring:\n%s", region, list)
		}
		file := rootFile(t, w, region, "sovereign-wiring.yaml")
		var obj map[string]interface{}
		if err := yaml.Unmarshal([]byte(file), &obj); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(obj["data"], data) {
			t.Errorf("%s: data %v, want %v", region, obj["data"], data)
		}
		for _, s := range []string{"kustomize.toolkit.fluxcd.io/substitute: disabled", "app.kubernetes.io/managed-by: flux", "catalyst.openova.io/change-id: "} {
			if !strings.Contains(file, s) {
				t.Errorf("%s: sovereign-wiring.yaml lacks %q", region, s)
			}
		}
		for _, s := range []string{"binaryData", "uid", "resourceVersion"} {
			if strings.Contains(file, s) {
				t.Errorf("%s: sovereign-wiring.yaml holds %q", region, s)
			}
		}
	}
}

// TestSeedRegionsWaitsForTheTunnelInTheWiring: the run waits for a tunnel that
// the ConfigMap wants and that has no mesh peers yet, and commits nothing.
func TestSeedRegionsWaitsForTheTunnelInTheWiring(t *testing.T) {
	w := fake.New()
	defer w.Close()
	a, b := regionCluster("a", "region-a"), regionCluster("b", "region-b")
	wire(a, finishedWiring("mesh-b"))
	unfinished := finishedWiring("mesh-a")
	delete(unfinished, "CILIUM_MESH_PEERS_JSON")
	wire(b, unfinished)
	peers := []Peer{{Key: "b", Cluster: b}}
	_, err := seedRegions(a, peers, w, "region-b")
	if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "the site tunnel of region region-b is not finished") {
		t.Errorf("error = %v, want a transient one naming region-b", err)
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits with an unfinished tunnel, want none", n)
	}
	wire(b, finishedWiring("mesh-a"))
	if _, err := seedRegions(a, peers, w, "region-b"); err != nil || len(w.Commits()) != 1 {
		t.Fatalf("finished tunnel: error %v, %d commits, want one", err, len(w.Commits()))
	}
}

// TestSeedRegionsWithoutWiring: a region without the ConfigMap gets no file and
// no line.
func TestSeedRegionsWithoutWiring(t *testing.T) {
	w := fake.New()
	defer w.Close()
	a, b := regionCluster("a", "region-a"), regionCluster("b", "region-b")
	wire(a, finishedWiring("mesh-b"))
	if _, err := seedRegions(a, []Peer{{Key: "b", Cluster: b}}, w, "region-b"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(regionRoot(t, w, "region-a"), "sovereign-wiring.yaml") || strings.Contains(regionRoot(t, w, "region-b"), "sovereign-wiring") {
		t.Errorf("want the wiring in the root of region-a alone")
	}
	for _, p := range w.Commits()[0].Paths {
		if strings.Contains(p, "/region-b/") && strings.Contains(p, "wiring") {
			t.Errorf("the commit writes %s", p)
		}
	}
}

// TestSeedRegionsRefusesASecretInTheWiring: a key that names a secret value
// stops the seed of every region; the error names the key, never the value.
func TestSeedRegionsRefusesASecretInTheWiring(t *testing.T) {
	w := fake.New()
	defer w.Close()
	a, b := regionCluster("a", "region-a"), regionCluster("b", "region-b")
	data := finishedWiring("mesh-a")
	data["SITE_TUNNEL_PRIVATE_KEY"] = "never-printed"
	wire(b, data)
	_, err := seedRegions(a, []Peer{{Key: "b", Cluster: b}}, w, "region-b")
	if err == nil || !strings.Contains(err.Error(), "the key SITE_TUNNEL_PRIVATE_KEY of ConfigMap flux-system/sovereign-wiring names a secret value") ||
		strings.Contains(err.Error(), "never-printed") {
		t.Errorf("error = %v, want one naming the key and not its value", err)
	}
	if n := len(w.Commits()); n != 0 {
		t.Errorf("%d commits, want none", n)
	}
}

// A region added after the hand-over read the kit with the first boot's own
// Secret. Its repository names the kit's pull Secret, which follows a new login
// of the registry; a source of any other kind is committed as it is.
func TestTheCatalogNamesTheKitsPullSecret(t *testing.T) {
	for _, tc := range []struct{ live, variable, want string }{
		{"kit-pull", "", "ghcr-pull"},
		{"kit-pull", "own-pull", "own-pull"},
		{"ghcr-pull", "own-pull", "ghcr-pull"},
		{"", "", ""},
	} {
		c, w := newCluster(), fake.New()
		if tc.live != "" {
			c.objects["OCIRepository/catalog"]["spec"].(map[string]interface{})["secretRef"] = map[string]interface{}{"name": tc.live}
		}
		if tc.variable != "" {
			c.objects["ConfigMap/sovereign-variables"]["data"].(map[string]interface{})["REGISTRY_PULL_SECRET"] = tc.variable
		}
		if _, err := seed(c, w); err != nil {
			t.Fatal(err)
		}
		var cat struct {
			Spec struct {
				SecretRef struct{ Name string }
			}
		}
		if err := yaml.Unmarshal([]byte(read(t, w, "source-catalog.yaml")), &cat); err != nil {
			t.Fatal(err)
		}
		if cat.Spec.SecretRef.Name != tc.want {
			t.Errorf("live %q, variable %q: the repository names %q, want %q", tc.live, tc.variable, cat.Spec.SecretRef.Name, tc.want)
		}
	}
}
