package flip

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"sigs.k8s.io/yaml"
)

const (
	fqdn    = "t1.example.invalid"
	release = "2.3.0"
)

var repo = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions"}

func docPath(region string) string {
	return "clusters/" + fqdn + "/regions/" + region + "/platform/root/" + variables
}

// document is a variables document as seed-repo commits it, consuming the
// origin registry over scheme.
func document(t *testing.T, local, scheme string) []byte {
	t.Helper()
	b, err := yaml.Marshal(map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "sovereign-variables", "namespace": "flux-system",
			"labels":      map[string]interface{}{"app.kubernetes.io/managed-by": "flux"},
			"annotations": map[string]interface{}{changeIDKey: "seed", "kustomize.toolkit.fluxcd.io/substitute": "disabled"}},
		"data": map[string]interface{}{"SOVEREIGN_FQDN": fqdn, keyConsume: "origin", keyHost: "harbor.parent.invalid",
			keyScheme: scheme, keyLocal: local, keyOrigin: "harbor.parent.invalid", "ORIGIN_REGISTRY_SCHEME": "https",
			"REGISTRY_PATH_CHARTS": "openova-io", "REGISTRY_PATH_RELEASE": "openova-io/release"}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func seeded(t *testing.T) *fake.Writer {
	w := fake.New()
	w.Put(repo, docPath("region-a"), document(t, "harbor.a."+fqdn, "https"))
	w.Put(repo, docPath("region-b"), document(t, "harbor.b."+fqdn, "http"))
	w.Put(repo, catPath("region-a"), catalogDoc("https", release))
	w.Put(repo, catPath("region-b"), catalogDoc("http", release))
	return w
}

func readDoc(t *testing.T, w gitwrite.Writer, region string) map[string]interface{} {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{region}), repo, docPath(region))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]interface{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestFlipCommitTouchesOnlyThreeKeys: one commit writes the document and the
// catalog of every region; in each document, only the three keys and the change ID differ, and
// REGISTRY_HOST is that region's own LOCAL_REGISTRY_HOST.
func TestFlipCommitTouchesOnlyThreeKeys(t *testing.T) {
	w := seeded(t)
	defer w.Close()
	before := map[string]map[string]interface{}{"region-a": readDoc(t, w, "region-a"), "region-b": readDoc(t, w, "region-b")}
	evidence, p, err := Flip(context.Background(), w, repo, fqdn, release)
	if err != nil {
		t.Fatal(err)
	}
	commits := w.Commits()
	if len(commits) != 1 || !samePaths(commits[0].Paths, docPath("region-a"), docPath("region-b"), catPath("region-a"), catPath("region-b")) {
		t.Fatalf("commits %+v, want one commit of both documents and both catalogs", commits)
	}
	if strings.Join(p.Origins, " ") != "harbor.parent.invalid" || strings.Join(p.Locals, " ") != "harbor.a."+fqdn+" harbor.b."+fqdn {
		t.Errorf("plan %+v", p)
	}
	if len(evidence) != 5 || !strings.HasPrefix(evidence[0], "commit ") {
		t.Errorf("evidence %v", evidence)
	}
	for region, old := range before {
		now := readDoc(t, w, region)
		od, nd := old["data"].(map[string]interface{}), now["data"].(map[string]interface{})
		var changed []string
		for k := range nd {
			if od[k] != nd[k] {
				changed = append(changed, k)
			}
		}
		// region-a consumed the origin over https, region-b over http.
		if want := map[string]int{"region-a": 2, "region-b": 3}[region]; len(nd) != len(od) || len(changed) != want {
			t.Errorf("%s: changed keys %v (of %d, was %d); want %d of SOVEREIGN_CONSUME, REGISTRY_HOST and REGISTRY_SCHEME", region, changed, len(nd), len(od), want)
		}
		if nd[keyConsume] != "local" || nd[keyHost] != od[keyLocal] || nd[keyScheme] != "https" {
			t.Errorf("%s: flipped to %v %v %v", region, nd[keyConsume], nd[keyHost], nd[keyScheme])
		}
		om, nm := old["metadata"].(map[string]interface{}), now["metadata"].(map[string]interface{})
		oa, na := om["annotations"].(map[string]interface{}), nm["annotations"].(map[string]interface{})
		if na[changeIDKey] == oa[changeIDKey] || na["kustomize.toolkit.fluxcd.io/substitute"] != "disabled" ||
			nm["labels"].(map[string]interface{})["app.kubernetes.io/managed-by"] != "flux" || nm["name"] != "sovereign-variables" {
			t.Errorf("%s: metadata %v", region, nm)
		}
	}
}

// TestFlipIsIdempotent: a second run commits nothing and says so.
func TestFlipIsIdempotent(t *testing.T) {
	w := seeded(t)
	defer w.Close()
	if _, _, err := Flip(context.Background(), w, repo, fqdn, release); err != nil {
		t.Fatal(err)
	}
	evidence, p, err := Flip(context.Background(), w, repo, fqdn, release)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(w.Commits()); n != 1 {
		t.Errorf("%d commits after two runs, want 1", n)
	}
	if len(evidence) != 4 || strings.Count(strings.Join(evidence, "\n"), "flipped already: ") != 4 || len(p.Origins) != 1 || len(p.Locals) != 2 || p.ChangeID == "" {
		t.Errorf("evidence %v plan %+v", evidence, p)
	}
}

// TestFlipFlipsTheRegionsLeft: a region flipped already is not written again.
func TestFlipFlipsTheRegionsLeft(t *testing.T) {
	w := seeded(t)
	defer w.Close()
	flipped, _, _, err := flipDocument(document(t, "harbor.a."+fqdn, "https"), "c1")
	if err != nil {
		t.Fatal(err)
	}
	w.Put(repo, docPath("region-a"), flipped)
	moved, _, err := flipCatalog(catalogDoc("https", release), flipped, release, "c1")
	if err != nil {
		t.Fatal(err)
	}
	w.Put(repo, catPath("region-a"), moved)
	if _, _, err := Flip(context.Background(), w, repo, fqdn, release); err != nil {
		t.Fatal(err)
	}
	if c := w.Commits(); len(c) != 1 || !samePaths(c[0].Paths, docPath("region-b"), catPath("region-b")) {
		t.Errorf("commits %+v, want region-b alone", c)
	}
}

// movingWriter changes the file after Flip read it, as a second writer would.
type movingWriter struct {
	*fake.Writer
	once sync.Once
}

func (m *movingWriter) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	b, sha, err := m.Writer.Read(ctx, s, r, path)
	m.once.Do(func() { m.Put(r, path, append(append([]byte{}, b...), []byte("# edited\n")...)) })
	return b, sha, err
}

// TestFlipWritesOnlyTheBlobItRead: a document changed between the read and
// the commit is not overwritten; the run may be retried.
func TestFlipWritesOnlyTheBlobItRead(t *testing.T) {
	m := &movingWriter{Writer: seeded(t)}
	defer m.Close()
	_, _, err := Flip(context.Background(), m, repo, fqdn, release)
	if !errors.Is(err, ops.ErrTransient) || !gitwrite.IsConflict(err) {
		t.Fatalf("err %v, want a transient conflict", err)
	}
	if n := len(m.Commits()); n != 0 {
		t.Errorf("%d commits, want none", n)
	}
}

// TestFlipRefusesDocumentsItCannotFlip: no region, no document, or a
// document without LOCAL_REGISTRY_HOST commits nothing.
func TestFlipRefusesDocumentsItCannotFlip(t *testing.T) {
	for name, put := range map[string]func(w *fake.Writer){
		"no region": func(*fake.Writer) {},
		"no document": func(w *fake.Writer) {
			w.Put(repo, "clusters/"+fqdn+"/regions/region-a/platform/root/other.yaml", []byte("a: b\n"))
		},
		"no local host": func(w *fake.Writer) { w.Put(repo, docPath("region-a"), document(t, "", "https")) },
		"not the ConfigMap": func(w *fake.Writer) {
			w.Put(repo, docPath("region-a"), []byte("kind: Secret\nmetadata:\n  name: sovereign-variables\ndata: {}\n"))
		},
	} {
		w := fake.New()
		put(w)
		if _, _, err := Flip(context.Background(), w, repo, fqdn, release); err == nil || errors.Is(err, ops.ErrTransient) {
			t.Errorf("%s: err %v, want a failure", name, err)
		}
		if n := len(w.Commits()); n != 0 {
			t.Errorf("%s: %d commits", name, n)
		}
		w.Close()
	}
}

// TestFlipMatchesUpstream: the three keys and values equal Flipped of
// core/controllers/pkg/upstream, which this module does not import.
func TestFlipMatchesUpstream(t *testing.T) {
	src, err := os.ReadFile(filepath.Clean("../../../../controllers/pkg/upstream/upstream.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`	out.Consume = "` + consumeLocal + `"`,
		`	out.RegistryHost = v.LocalRegistryHost`,
		`	out.RegistryScheme = "` + schemeLocal + `"`,
		`	{key: "` + keyConsume + `", str: func(v *Variables) *string { return &v.Consume }},`,
		`	{key: "` + keyHost + `", str: func(v *Variables) *string { return &v.RegistryHost }},`,
		`	{key: "` + keyScheme + `", str: func(v *Variables) *string { return &v.RegistryScheme }},`,
		`	{key: "` + keyLocal + `", str: func(v *Variables) *string { return &v.LocalRegistryHost }},`,
		`	{key: "` + keyOrigin + `", str: func(v *Variables) *string { return &v.OriginRegistryHost }},`,
	} {
		if strings.Count(string(src), "\n"+line+"\n") != 1 {
			t.Errorf("core/controllers/pkg/upstream/upstream.go has no line %s", line)
		}
	}
}

// fakeCluster answers List from objects keyed by resource and Get from paths;
// step advances them, so a cluster can converge between two checks; Send is
// recorded in sent and applied by onSend.
type fakeCluster struct {
	mu      sync.Mutex
	objects map[string][]map[string]interface{}
	paths   map[string]map[string]interface{}
	sent    []string
	err     error
	calls   int
	step    func(f *fakeCluster)
	onSend  func(f *fakeCluster, method, path string, body map[string]interface{})
}

func (f *fakeCluster) List(_ context.Context, _, resource string) ([]map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if resource == "gitrepositories" {
		f.calls++
		if f.step != nil {
			f.step(f)
		}
	}
	return f.objects[resource], f.err
}

func (f *fakeCluster) Get(_ context.Context, path string) (map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if path == controller {
		f.calls++
		if f.step != nil {
			f.step(f)
		}
	}
	return f.paths[path], f.err
}

func (f *fakeCluster) Send(_ context.Context, method, path string, body map[string]interface{}) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, method+" "+path)
	if f.onSend != nil {
		f.onSend(f, method, path, body)
	}
	return f.err
}

func obj(ns, name string, spec map[string]interface{}, gen, observed int64, conds ...string) map[string]interface{} {
	var cs []interface{}
	for i := 0; i+1 < len(conds); i += 2 {
		cs = append(cs, map[string]interface{}{"type": conds[i], "status": conds[i+1], "message": conds[i] + " says so"})
	}
	meta := map[string]interface{}{"name": name}
	if ns != "" {
		meta["namespace"] = ns
	}
	if gen > 0 {
		meta["generation"] = gen
	}
	return map[string]interface{}{"metadata": meta, "spec": spec,
		"status": map[string]interface{}{"observedGeneration": observed, "conditions": cs}}
}

func healthy() map[string][]map[string]interface{} {
	return map[string][]map[string]interface{}{
		"gitrepositories": {obj("flux-system", "sovereign", map[string]interface{}{"url": "http://gitea-http.gitea.svc:3000/openova/sovereign-regions"}, 2, 2, "Ready", "True")},
		"ocirepositories": {obj("flux-system", "catalog", map[string]interface{}{"url": "oci://harbor.a." + fqdn + "/openova-io/release/catalyst-kit"}, 1, 1, "Ready", "True")},
		"helmrepositories": {
			obj("flux-system", "bp-cilium", map[string]interface{}{"type": "oci", "url": "oci://harbor.a." + fqdn + "/openova-io"}, 3, 0),
			obj("flux-system", "jetstack", map[string]interface{}{"url": "https://harbor.a." + fqdn + "/chartrepo/jetstack"}, 1, 1, "Ready", "True"),
		},
		"providers": {obj("", "provider-opentofu", map[string]interface{}{"package": "xpkg.upbound.io/upbound/provider-opentofu@sha256:ab"}, 1, 1, "Installed", "True", "Healthy", "True")},
		"functions": {obj("", "function-patch-and-transform", map[string]interface{}{"package": "xpkg.upbound.io/crossplane-contrib/function-patch-and-transform:v0.11.2"}, 1, 1, "Installed", "True", "Healthy", "True")},
	}
}

// TestFlipFailsListingLaggards: after the timeout the error names every
// object that lags and why, a catalog left at the origin among them; an OCI
// HelmRepository without Ready is exempt and not named.
func TestFlipFailsListingLaggards(t *testing.T) {
	a := &fakeCluster{objects: healthy()}
	b := &fakeCluster{objects: healthy()}
	b.objects["helmrepositories"] = append(b.objects["helmrepositories"],
		obj("flux-system", "bp-harbor", map[string]interface{}{"type": "oci", "url": "oci://harbor.parent.invalid/openova-io"}, 1, 1))
	b.objects["gitrepositories"] = append(b.objects["gitrepositories"],
		obj("flux-system", "stale", map[string]interface{}{"url": "https://gitea.example.invalid/x"}, 3, 2, "Ready", "True"),
		obj("flux-system", "broken", map[string]interface{}{"url": "https://gitea.example.invalid/y"}, 1, 1, "Ready", "False"))
	b.objects["ocirepositories"] = []map[string]interface{}{
		obj("flux-system", "catalog", map[string]interface{}{"url": "oci://harbor.parent.invalid/release/catalyst-kit"}, 1, 1, "Ready", "True")}
	b.objects["providers"] = append(b.objects["providers"],
		obj("", "provider-parent", map[string]interface{}{"package": "harbor.parent.invalid/proxy-xpkg/upbound/provider-x:v1"}, 1, 1, "Installed", "True", "Healthy", "True"),
		obj("", "provider-sick", map[string]interface{}{"package": "harbor.b." + fqdn + "/xpkg/provider-y:v1"}, 1, 1, "Installed", "True", "Healthy", "False"))
	_, err := Await(context.Background(), []Target{{"primary", a}, {"region-b", b}}, []string{"harbor.parent.invalid"}, 20*time.Millisecond, time.Millisecond)
	if err == nil || errors.Is(err, ops.ErrTransient) {
		t.Fatalf("err %v, want a failure", err)
	}
	msg := err.Error()
	for _, want := range []string{
		"6 object(s) still lag",
		"region-b GitRepository flux-system/broken: Ready is False: Ready says so",
		"region-b GitRepository flux-system/stale: generation 3 is not reconciled yet (observed 2)",
		"region-b OCIRepository flux-system/catalog: url oci://harbor.parent.invalid/release/catalyst-kit names the origin registry harbor.parent.invalid",
		"region-b HelmRepository flux-system/bp-harbor: url oci://harbor.parent.invalid/openova-io names the origin registry harbor.parent.invalid",
		"region-b Provider provider-parent: package harbor.parent.invalid/proxy-xpkg/upbound/provider-x:v1 names the origin registry harbor.parent.invalid",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q:\n%s", want, msg)
		}
	}
	if !strings.Contains(msg, "region-b Provider provider-sick: Healthy is False") {
		t.Errorf("error lacks the unhealthy provider:\n%s", msg)
	}
	if strings.Contains(msg, "primary") || strings.Contains(msg, "bp-cilium") {
		t.Errorf("error names an object that does not lag:\n%s", msg)
	}
}

// TestAwaitWaitsForTheSourcesToFollow: a source that names the origin at the
// first check and the local registry at the next does not fail the wait.
func TestAwaitWaitsForTheSourcesToFollow(t *testing.T) {
	c := &fakeCluster{objects: healthy()}
	c.objects["helmrepositories"][0]["spec"].(map[string]interface{})["url"] = "oci://harbor.parent.invalid/openova-io"
	c.step = func(f *fakeCluster) {
		if f.calls == 3 {
			f.objects["helmrepositories"][0]["spec"].(map[string]interface{})["url"] = "oci://harbor.a." + fqdn + "/openova-io"
		}
	}
	evidence, err := Await(context.Background(), []Target{{"primary", c}}, []string{"harbor.parent.invalid"}, 5*time.Second, time.Millisecond)
	if err != nil || c.calls != 3 {
		t.Fatalf("err %v after %d checks", err, c.calls)
	}
	if len(evidence) != 1 || evidence[0] != "region primary: 6 sources and packages ready, none names harbor.parent.invalid" {
		t.Errorf("evidence %v", evidence)
	}
}

// TestAwaitUnreadableClusterIsTransient: a cluster that never answers ends
// the wait with a failure the caller may retry.
func TestAwaitUnreadableClusterIsTransient(t *testing.T) {
	c := &fakeCluster{err: ops.Transient(errors.New("connection refused"))}
	_, err := Await(context.Background(), []Target{{"region-b", c}}, nil, 5*time.Millisecond, time.Millisecond)
	if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "region-b: cannot list gitrepositories") {
		t.Fatalf("err %v", err)
	}
}

// TestPeerKubeconfigs: each <region>.yaml of the folder is a peer whose API
// server is read with the token and CA of its current context; an absent
// resource lists nothing; an absent folder is no peer.
func TestPeerKubeconfigs(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer peer-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/apis/source.toolkit.fluxcd.io/v1/gitrepositories" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"x","namespace":"flux-system","generation":2}}]}`))
	}))
	defer srv.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	dir := t.TempDir()
	kc := "apiVersion: v1\nkind: Config\ncurrent-context: b\nclusters:\n- name: other\n  cluster:\n    server: https://127.0.0.1:1\n" +
		"- name: b\n  cluster:\n    server: " + srv.URL + "\n    certificate-authority-data: " + base64.StdEncoding.EncodeToString(ca) +
		"\nusers:\n- name: b\n  user:\n    token: peer-token\ncontexts:\n- name: other\n  context: {cluster: other, user: b}\n- name: b\n  context: {cluster: b, user: b}\n"
	if err := os.WriteFile(filepath.Join(dir, "region-b.yaml"), []byte(kc), 0o600); err != nil {
		t.Fatal(err)
	}
	peers, err := peerClusters(dir)
	if err != nil || len(peers) != 1 || peers[0].Name != "region-b" {
		t.Fatalf("peers %v err %v", peers, err)
	}
	items, err := peers[0].Cluster.List(context.Background(), "source.toolkit.fluxcd.io/v1", "gitrepositories")
	if err != nil || len(items) != 1 || objectName(items[0]) != "flux-system/x" {
		t.Fatalf("items %v err %v", items, err)
	}
	if items, err := peers[0].Cluster.List(context.Background(), "pkg.crossplane.io/v1", "functions"); err != nil || items != nil {
		t.Errorf("an unserved resource gave %v %v", items, err)
	}
	if none, err := peerClusters(filepath.Join(dir, "absent")); err != nil || len(none) != 0 {
		t.Errorf("absent folder: %v %v", none, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "region-c.yaml"), []byte("contexts: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := peerClusters(dir); err == nil {
		t.Error("a kubeconfig without a context was accepted")
	}
}

// TestHost: the host of a URL, an image reference and a URL with a user.
func TestHost(t *testing.T) {
	for in, want := range map[string]string{
		"oci://harbor.parent.invalid/openova-io":      "harbor.parent.invalid",
		"https://u@gitea.example.invalid:3000/a/b":    "gitea.example.invalid:3000",
		"xpkg.upbound.io/upbound/provider-x@sha256:a": "xpkg.upbound.io",
		"": "",
	} {
		if got := host(in); got != want {
			t.Errorf("host(%q) = %q, want %q", in, got, want)
		}
	}
}

// pemCert is a self-signed certificate of cn, in PEM.
func pemCert(t *testing.T, cn string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func b64(parts ...[]byte) string { return base64.StdEncoding.EncodeToString(cat(parts...)) }

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

const wildcard = "/api/v1/namespaces/kube-system/secrets/sovereign-wildcard-tls-t1-example-invalid"

var notACert = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("the key stays in kube-system")})

// status is a status of source-controller as the API server gives it: a count
// of 0 is left out.
func status(observed string, counts ...int) map[string]interface{} {
	st := map[string]interface{}{"observedGeneration": json.Number(observed)}
	for i, k := range []string{"replicas", "updatedReplicas", "readyReplicas", "availableReplicas"} {
		if counts[i] > 0 {
			st[k] = json.Number(fmt.Sprint(counts[i]))
		}
	}
	return st
}

// rolling are the statuses a Deployment of one replica shows after a PATCH of
// its template (generation 5), one per read, before it is rolled out: the old
// status, complete, of generation 4; the new generation observed and no pod
// updated; the updated pod not Ready; Ready and not yet available.
var rolling = []map[string]interface{}{status("4", 1, 1, 1, 1), status("5", 1, 0, 1, 1), status("5", 1, 1, 0, 0), status("5", 1, 1, 1, 0)}

// region is a cluster whose wildcard Secret holds data (none when nil) and
// whose source-controller, like a real one, takes a PATCH as a new generation
// and nothing else: at each next read its status is the next of rolling, then
// it is rolled out (never, when stuck).
func region(data map[string]interface{}, stuck bool) *fakeCluster {
	f := &fakeCluster{paths: map[string]map[string]interface{}{controller: {
		"metadata": map[string]interface{}{"generation": json.Number("4")}, "spec": map[string]interface{}{"replicas": json.Number("1")},
		"status": status("4", 1, 1, 1, 1)}}}
	if data != nil {
		f.paths[wildcard] = map[string]interface{}{"data": data}
	}
	restarted := -1
	f.onSend = func(f *fakeCluster, method, path string, body map[string]interface{}) {
		switch {
		case method == http.MethodPost:
			f.paths[path+"/"+fmt.Sprint(field(body, "metadata", "name"))] = body
		case method == http.MethodPut:
			f.paths[path] = body
		case path == controller:
			dep := f.paths[controller]
			dep["spec"].(map[string]interface{})["template"] = field(body, "spec", "template")
			dep["metadata"].(map[string]interface{})["generation"] = json.Number("5")
			restarted = f.calls
		}
	}
	f.step = func(f *fakeCluster) {
		switch i := f.calls - restarted - 1; {
		case restarted < 0 || i < 0:
		case i < len(rolling):
			f.paths[controller]["status"] = rolling[i]
		case !stuck:
			f.paths[controller]["status"] = status("5", 1, 1, 1, 1)
		}
	}
	return f
}

// rolledOut says whether the source-controller of c has the status of a
// finished rollout; the tests judge it without rollout.
func rolledOut(c *fakeCluster) bool {
	return reflect.DeepEqual(c.paths[controller]["status"], status("5", 1, 1, 1, 1))
}

// TestRolloutRequiresEveryCount: the wait holds while the generation is not
// observed, and while any one of the four counts differs from spec.replicas,
// each alone (no real Deployment has fewer Ready than available pods, so only
// this table shows readyReplicas short alone); an absent count prints absent.
func TestRolloutRequiresEveryCount(t *testing.T) {
	for want, st := range map[string]map[string]interface{}{
		"generation 5 is not observed yet (observed 4)": status("4", 1, 1, 1, 1),
		"status.replicas is 2, want 1":                  status("5", 2, 1, 1, 1),
		"status.updatedReplicas is absent, want 1":      status("5", 1, 0, 1, 1),
		"status.readyReplicas is absent, want 1":        status("5", 1, 1, 0, 1),
		"status.availableReplicas is absent, want 1":    status("5", 1, 1, 1, 0),
		"": status("5", 1, 1, 1, 1),
	} {
		dep := map[string]interface{}{"metadata": map[string]interface{}{"generation": json.Number("5")}, "spec": map[string]interface{}{"replicas": json.Number("1")}, "status": st}
		if got := rollout(dep); got != want {
			t.Errorf("status %v: %q, want %q", st, got, want)
		}
	}
}

// TestTrustTakesTheRegistryChain: the chain comes from ca.crt, or from
// tls.crt when ca.crt is empty; only certificates reach the Secret, under
// ca.crt alone; source-controller restarts with the chain's hash; a second
// run sends nothing. A chain of a public authority is written as well: the
// flip writes the chain whoever issued it.
func TestTrustTakesTheRegistryChain(t *testing.T) {
	ca, leaf, staging, public := pemCert(t, "Staging Root"), pemCert(t, "*.t1.example.invalid"), pemCert(t, "Staging Intermediate"), pemCert(t, "Public Intermediate")
	for name, tc := range map[string]struct {
		data map[string]interface{}
		want []byte
	}{
		"ca.crt":                       {map[string]interface{}{"ca.crt": b64(ca), "tls.crt": b64(leaf, staging), "tls.key": b64(notACert)}, ca},
		"tls.crt when ca.crt is empty": {map[string]interface{}{"ca.crt": "", "tls.crt": b64(leaf, notACert, staging)}, cat(leaf, staging)},
		"a public authority's chain":   {map[string]interface{}{"tls.crt": b64(leaf, public)}, cat(leaf, public)},
	} {
		c := region(tc.data, false)
		e, err := Trust(context.Background(), Target{"region-b", c}, fqdn, time.Now().Add(5*time.Second), time.Millisecond)
		sum := sha256.Sum256(tc.want)
		hash := hex.EncodeToString(sum[:])
		secret := c.paths[chainStore+"/"+chainSecret]
		data, _ := field(secret, "data").(map[string]interface{})
		if err != nil || len(data) != 1 || data[chainKey] != b64(tc.want) || !strings.Contains(e, " "+hash[:12]+" ") {
			t.Errorf("%s: evidence %q err %v Secret %v", name, e, err, secret)
		}
		if field(c.paths[controller], "spec", "template", "metadata", "annotations", chainAnnotation) != hash ||
			strings.Join(c.sent, ",") != "POST "+chainStore+",PATCH "+controller {
			t.Errorf("%s: sent %v", name, c.sent)
		}
		if _, err := Trust(context.Background(), Target{"region-b", c}, fqdn, time.Now().Add(time.Second), time.Millisecond); err != nil || len(c.sent) != 2 {
			t.Errorf("%s: a second run sent %v (%v)", name, c.sent, err)
		}
	}
}

// TestTrustReplacesAnOlderChainAndWaitsForTheNewPod: another chain in the
// Secret is replaced, and Trust reads every status of rolling and returns only
// at the rolled-out one; a pod that never gets available fails the step.
func TestTrustReplacesAnOlderChainAndWaitsForTheNewPod(t *testing.T) {
	ca := pemCert(t, "Staging Root")
	c := region(map[string]interface{}{"ca.crt": b64(ca)}, false)
	c.paths[chainStore+"/"+chainSecret] = map[string]interface{}{"metadata": map[string]interface{}{"name": chainSecret}, "data": map[string]interface{}{chainKey: b64(pemCert(t, "Older Root"))}}
	if _, err := Trust(context.Background(), Target{"primary", c}, fqdn, time.Now().Add(5*time.Second), time.Millisecond); err != nil || c.calls != 2+len(rolling) || !rolledOut(c) {
		t.Fatalf("err %v after %d reads of source-controller, want %d: one before the PATCH, one per status of rolling, then the rolled-out one", err, c.calls, 2+len(rolling))
	}
	if strings.Join(c.sent, ",") != "PUT "+chainStore+"/"+chainSecret+",PATCH "+controller || field(c.paths[chainStore+"/"+chainSecret], "data", chainKey) != b64(ca) {
		t.Errorf("sent %v", c.sent)
	}
	stuck := region(map[string]interface{}{"ca.crt": b64(ca)}, true)
	_, err := Trust(context.Background(), Target{"primary", stuck}, fqdn, time.Now().Add(20*time.Millisecond), time.Millisecond)
	if err == nil || err.Error() != "primary: flux-system/source-controller did not restart with the registry chain: status.availableReplicas is absent, want 1" {
		t.Errorf("err %v", err)
	}
}

// TestTrustRefusesASourceControllerWithoutAReplica: at 0 replicas the API
// server leaves every count out of the status; the step fails at the first
// read after the PATCH, naming the Deployment, and commits nothing.
func TestTrustRefusesASourceControllerWithoutAReplica(t *testing.T) {
	w, c := seeded(t), region(map[string]interface{}{"ca.crt": b64(pemCert(t, "Staging Root"))}, false)
	defer w.Close()
	c.paths[controller]["spec"].(map[string]interface{})["replicas"] = json.Number("0")
	c.paths[controller]["status"] = status("4", 0, 0, 0, 0)
	c.step = nil
	_, err := run(context.Background(), w, repo, fqdn, []Target{{"primary", c}}, time.Now().Add(2*time.Second), time.Millisecond)
	want := "primary: flux-system/source-controller has no replica (spec.replicas is 0), so no pod can start with the registry chain; scale it up and run the step again; nothing is committed"
	if err == nil || err.Error() != want || c.calls != 2 || len(w.Commits()) != 0 {
		t.Errorf("err %v after %d reads of source-controller, %d commits", err, c.calls, len(w.Commits()))
	}
}

// checkedWriter calls atCommit just before each commit.
type checkedWriter struct {
	*fake.Writer
	atCommit func()
}

func (w checkedWriter) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	w.atCommit()
	return w.Writer.Commit(ctx, c)
}

// TestRunTrustsEveryRegionThenCommitsThenWaitsInEvery: with two regions, the
// chain is written and source-controller restarted and rolled out in both
// before the one commit; after it the sources and packages and the charts of
// both are waited for; a region that does not roll out stops the run before
// any commit; a second run neither restarts nor commits.
func TestRunTrustsEveryRegionThenCommitsThenWaitsInEvery(t *testing.T) {
	ca := pemCert(t, "Staging Root")
	cluster := func(stuck bool) *fakeCluster {
		c, charts := region(map[string]interface{}{"ca.crt": b64(ca)}, stuck), chartRegion(handled("True", "pulled"))
		trust := c.onSend
		c.objects = healthy()
		c.objects["helmcharts"] = charts.objects["helmcharts"]
		c.onSend = func(f *fakeCluster, method, path string, body map[string]interface{}) {
			trust(f, method, path, body)
			charts.onSend(f, method, path, body)
		}
		return c
	}
	a, b := cluster(false), cluster(false)
	targets := []Target{{"primary", a}, {"region-b", b}}
	var atCommit []string
	w := checkedWriter{seeded(t), func() {
		for _, tg := range targets {
			c := tg.Cluster.(*fakeCluster)
			atCommit = append(atCommit, fmt.Sprintf("%s %s rolled out %v", tg.Name, strings.Join(c.sent, ","), rolledOut(c)))
		}
	}}
	defer w.Close()
	evidence, err := run(context.Background(), w, repo, fqdn, targets, time.Now().Add(5*time.Second), time.Millisecond)
	restarted := "POST " + chainStore + ",PATCH " + controller + " rolled out true"
	if err != nil || len(w.Commits()) != 1 || strings.Join(atCommit, "; ") != "primary "+restarted+"; region-b "+restarted {
		t.Fatalf("err %v, %d commits; at the commit: %v", err, len(w.Commits()), atCommit)
	}
	for i, want := range map[int]string{7: "region primary: 6 sources and packages ready, none names harbor.parent.invalid",
		8:  "region region-b: 6 sources and packages ready, none names harbor.parent.invalid",
		9:  "region primary: 1 chart(s) of the local registry handled reconcile request ",
		10: "region region-b: 1 chart(s) of the local registry handled reconcile request "} {
		if len(evidence) != 11 || !strings.HasPrefix(evidence[i], want) {
			t.Fatalf("evidence %q, want line %d %q", evidence, i, want)
		}
	}
	for _, c := range []*fakeCluster{a, b} {
		if got := strings.Join(c.sent, ","); got != "POST "+chainStore+",PATCH "+controller+","+chartPath {
			t.Errorf("sent %v, want the chain, the restart, then the chart's reconcile request", c.sent)
		}
	}
	if _, err := run(context.Background(), w, repo, fqdn, targets, time.Now().Add(5*time.Second), time.Millisecond); err != nil || len(w.Commits()) != 1 ||
		strings.Count(strings.Join(a.sent, ",")+","+strings.Join(b.sent, ","), "PATCH "+controller) != 2 {
		t.Errorf("a second run: err %v, %d commits, sent %v and %v", err, len(w.Commits()), a.sent, b.sent)
	}
	stuck := checkedWriter{seeded(t), func() {}}
	defer stuck.Close()
	_, err = run(context.Background(), stuck, repo, fqdn, []Target{{"primary", cluster(false)}, {"region-b", cluster(true)}}, time.Now().Add(500*time.Millisecond), time.Millisecond)
	if err == nil || !strings.HasPrefix(err.Error(), "region-b: flux-system/source-controller did not restart") || len(stuck.Commits()) != 0 {
		t.Errorf("a region that does not roll out: err %v, %d commits", err, len(stuck.Commits()))
	}
}

// TestFlipRefusesWithoutARegistryCertificate: with no certificate under
// ca.crt or tls.crt, nothing is written and nothing is committed.
func TestFlipRefusesWithoutARegistryCertificate(t *testing.T) {
	for name, data := range map[string]map[string]interface{}{"no Secret": nil, "no certificate": {"ca.crt": "", "tls.crt": b64(notACert)}} {
		w, c := seeded(t), region(data, false)
		_, err := run(context.Background(), w, repo, fqdn, []Target{{"primary", c}}, time.Now().Add(time.Second), time.Millisecond)
		want := "primary: kube-system/sovereign-wildcard-tls-t1-example-invalid holds no certificate under ca.crt or tls.crt, so the source controller cannot be given the registry's chain; nothing is committed"
		if err == nil || err.Error() != want || len(w.Commits()) != 0 || len(c.sent) != 0 {
			t.Errorf("%s: err %v, %d commits, sent %v", name, err, len(w.Commits()), c.sent)
		}
		w.Close()
	}
}

// chartRegion has the sources and charts of the chart wait; handle is what
// the source controller does with a reconcile request.
func chartRegion(handle func(chart map[string]interface{})) *fakeCluster {
	src := func(ns, name, typ, url string) map[string]interface{} {
		return obj(ns, name, map[string]interface{}{"type": typ, "url": url}, 1, 1)
	}
	chart := func(ns, name, kind, source string) map[string]interface{} {
		return obj(ns, name, map[string]interface{}{"sourceRef": map[string]interface{}{"kind": kind, "name": source}}, 1, 1, "Ready", "True")
	}
	return &fakeCluster{objects: map[string][]map[string]interface{}{
		"helmrepositories": {src("flux-system", "bp-cilium", "oci", "oci://harbor.a."+fqdn+"/openova-io"),
			src("flux-system", "bp-parent", "oci", "oci://harbor.parent.invalid/openova-io"),
			src("flux-system", "jetstack", "", "https://harbor.a."+fqdn+"/chartrepo/jetstack"),
			src("vcluster-system", "loft", "", "https://charts.loft.sh")},
		"helmcharts": {chart("flux-system", "flux-system-bp-cilium", "HelmRepository", "bp-cilium"),
			chart("flux-system", "flux-system-bp-parent", "HelmRepository", "bp-parent"),
			chart("flux-system", "cert-manager", "HelmRepository", "jetstack"),
			chart("vcluster-system", "vcluster", "HelmRepository", "loft"),
			chart("flux-system", "from-git", "GitRepository", "bp-cilium")},
	}, onSend: func(f *fakeCluster, _, path string, body map[string]interface{}) {
		for _, c := range f.objects["helmcharts"] {
			if path == "/apis/source.toolkit.fluxcd.io/v1/namespaces/"+objectName(c)[:strings.Index(objectName(c), "/")]+"/helmcharts/"+fmt.Sprint(field(c, "metadata", "name")) {
				c["metadata"].(map[string]interface{})["annotations"] = field(body, "metadata", "annotations")
				handle(c)
			}
		}
	}}
}

// handled marks the request of chart handled, with Ready status and message.
func handled(status, msg string) func(map[string]interface{}) {
	return func(c map[string]interface{}) {
		c["status"] = map[string]interface{}{"lastHandledReconcileAt": field(c, "metadata", "annotations", requestedAt),
			"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": status, "message": msg}}}
	}
}

const chartPath = "PATCH /apis/source.toolkit.fluxcd.io/v1/namespaces/flux-system/helmcharts/flux-system-bp-cilium"

// TestAwaitChartsPullAgainFromTheLocalRegistry: only the chart of an OCI
// HelmRepository on a local host is asked; it is done once it handled the
// request and is Ready.
func TestAwaitChartsPullAgainFromTheLocalRegistry(t *testing.T) {
	c := chartRegion(handled("True", "pulled"))
	e, err := AwaitCharts(context.Background(), []Target{{"primary", c}}, []string{"harbor.a." + fqdn}, "chg-1", time.Now().Add(5*time.Second), time.Millisecond)
	if err != nil || strings.Join(e, ",") != "region primary: 1 chart(s) of the local registry handled reconcile request chg-1 and are Ready" {
		t.Fatalf("evidence %v err %v", e, err)
	}
	if strings.Join(c.sent, ",") != chartPath {
		t.Errorf("sent %v; a chart whose source is not a flipped OCI repository was touched", c.sent)
	}
}

// TestAwaitChartsNamesAChartThatNeverHandlesTheRequest: Ready alone is not
// enough; the chart lags until the limit and the error names it.
func TestAwaitChartsNamesAChartThatNeverHandlesTheRequest(t *testing.T) {
	c := chartRegion(func(map[string]interface{}) {})
	_, err := AwaitCharts(context.Background(), []Target{{"primary", c}}, []string{"harbor.a." + fqdn}, "chg-1", time.Now().Add(20*time.Millisecond), time.Millisecond)
	if err == nil || errors.Is(err, ops.ErrTransient) || err.Error() != "1 chart(s) still lag: primary HelmChart flux-system/flux-system-bp-cilium: has not handled reconcile request chg-1 (Ready is True)" {
		t.Fatalf("err %v", err)
	}
	if strings.Join(c.sent, ",") != chartPath {
		t.Errorf("sent %v, want the one request once", c.sent)
	}
}

// TestAwaitChartsFailsWithTheChartsMessage: a chart that handled the request
// and is not Ready fails the step at once with its own message.
func TestAwaitChartsFailsWithTheChartsMessage(t *testing.T) {
	msg := "failed to get chart version: tls: failed to verify certificate: x509: certificate signed by unknown authority"
	c := chartRegion(handled("False", msg))
	_, err := AwaitCharts(context.Background(), []Target{{"primary", c}}, []string{"harbor.a." + fqdn}, "chg-1", time.Now().Add(2*time.Second), time.Millisecond)
	if err == nil || err.Error() != "1 chart(s) did not pull from the local registry: primary HelmChart flux-system/flux-system-bp-cilium: "+msg {
		t.Fatalf("err %v", err)
	}
}

// TestAPIServerReadsAndWrites: an absent object is nil; a PATCH is a merge
// patch; a conflict is transient, a refusal is not.
func TestAPIServerReadsAndWrites(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Content-Type"))
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/namespaces/x/secrets/a":
			_, _ = w.Write([]byte(`{"data":{"k":"v"}}`))
		case "PATCH /api/v1/namespaces/x/secrets/a":
			_, _ = w.Write([]byte(`{}`))
		case "PUT /api/v1/namespaces/x/secrets/a":
			w.WriteHeader(http.StatusConflict)
		case "POST /api/v1/namespaces/x/secrets":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	a, ctx := newAPIServer(srv.URL, "t", &tls.Config{MinVersion: tls.VersionTLS12}), context.Background()
	if o, err := a.Get(ctx, "/api/v1/namespaces/x/secrets/absent"); o != nil || err != nil {
		t.Errorf("absent: %v %v", o, err)
	}
	if o, err := a.Get(ctx, "/api/v1/namespaces/x/secrets/a"); field(o, "data", "k") != "v" || err != nil {
		t.Errorf("get: %v %v", o, err)
	}
	if err := a.Send(ctx, http.MethodPatch, "/api/v1/namespaces/x/secrets/a", map[string]interface{}{}); err != nil {
		t.Errorf("patch: %v", err)
	}
	if err := a.Send(ctx, http.MethodPut, "/api/v1/namespaces/x/secrets/a", map[string]interface{}{}); !errors.Is(err, ops.ErrTransient) {
		t.Errorf("conflict: %v", err)
	}
	if err := a.Send(ctx, http.MethodPost, "/api/v1/namespaces/x/secrets", map[string]interface{}{}); err == nil || errors.Is(err, ops.ErrTransient) {
		t.Errorf("forbidden: %v", err)
	}
	if err := a.Send(ctx, http.MethodPut, "/api/v1/namespaces/x/secrets/b", map[string]interface{}{}); err == nil {
		t.Error("a write to an absent object passed")
	}
	if seen[2] != "PATCH /api/v1/namespaces/x/secrets/a application/merge-patch+json" || seen[3] != "PUT /api/v1/namespaces/x/secrets/a application/json" {
		t.Errorf("requests %v", seen)
	}
}
