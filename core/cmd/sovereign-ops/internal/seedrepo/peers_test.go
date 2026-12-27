package seedrepo

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

// regionCluster is the cluster of one region: its ConfigMap
// sovereign-variables names the region key and the region folder.
func regionCluster(key, label string) *fakeCluster {
	c := newCluster()
	d := c.objects["ConfigMap/sovereign-variables"]["data"].(map[string]interface{})
	d["SOVEREIGN_REGION_KEY"] = key
	d["SOVEREIGN_REGION_CANONICAL_LABEL"] = label
	return c
}

func seedRegions(local Cluster, peers []Peer, w *fake.Writer, followers ...string) ([]string, error) {
	return SeedRegions(context.Background(), local, peers, func(string) (gitwrite.Writer, error) { return w, nil },
		"region-a", followers, repo)
}

func regionRoot(t *testing.T, w *fake.Writer, region string) string {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{region}), repo,
		"clusters/"+fqdn+"/regions/"+region+"/platform/root/kustomization.yaml")
	if err != nil {
		t.Fatalf("read the root of %s: %v", region, err)
	}
	return string(b)
}

func TestSeedRegionsSecondRegionUnreadable(t *testing.T) {
	cases := map[string]Peer{
		"the follower's API server fails": {Key: "b", Cluster: &fakeCluster{err: ops.Transient(errors.New("dial tcp 10.0.2.1:6443: connection refused"))}},
		"the follower's kubeconfig fails": {Key: "b", Err: errors.New("b.yaml: no context")},
	}
	for name, peer := range cases {
		t.Run(name, func(t *testing.T) {
			w := fake.New()
			defer w.Close()
			_, err := seedRegions(regionCluster("a", "region-a"), []Peer{peer}, w, "region-b")
			if err == nil || !strings.HasPrefix(err.Error(), "region b: ") || !strings.Contains(err.Error(), "nothing is committed") {
				t.Fatalf("error = %v, want one naming region b", err)
			}
			if peer.Err == nil && !errors.Is(err, ops.ErrTransient) {
				t.Fatalf("error = %v, want it transient (exit 75, the Job retries)", err)
			}
			if n := len(w.Commits()); n != 0 {
				t.Fatalf("%d commits, want none: never a seed with a region missing", n)
			}
		})
	}
}

func TestSeedRegionsMissingFollower(t *testing.T) {
	w := fake.New()
	defer w.Close()
	other := Peer{Key: "c", Cluster: regionCluster("c", "region-c")}
	_, err := seedRegions(regionCluster("a", "region-a"), []Peer{other}, w, "region-b")
	if err == nil || !strings.Contains(err.Error(), "the follower region region-b cannot be read") {
		t.Fatalf("error = %v, want one naming the follower region-b", err)
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits, want none", n)
	}
}

func TestSeedRegionsSeedsEveryRegion(t *testing.T) {
	w := fake.New()
	defer w.Close()
	peers := []Peer{{Key: "b", Cluster: regionCluster("b", "region-b")}}
	ev, err := seedRegions(regionCluster("a", "region-a"), peers, w, "region-b")
	if err != nil {
		t.Fatal(err)
	}
	commits := w.Commits()
	if len(commits) != 1 || len(ev) != 11 || ev[0] != "commit "+commits[0].SHA {
		t.Fatalf("%d commits, evidence %q: want every region in one commit", len(commits), ev)
	}
	want := "\nSeeded-Roots: clusters/" + fqdn + "/regions/region-a/platform/root/, clusters/" + fqdn + "/regions/region-b/platform/root/"
	if !strings.HasPrefix(commits[0].Message, commitSummary+"\n") || !strings.Contains(commits[0].Message, want) {
		t.Fatalf("the commit message is %q: want the fixed summary and both roots in the trailer", commits[0].Message)
	}
	for _, region := range []string{"region-a", "region-b"} {
		if !strings.Contains(regionRoot(t, w, region), "sovereign-variables.yaml") {
			t.Fatalf("the root of %s does not list sovereign-variables.yaml", region)
		}
		if !strings.Contains(strings.Join(commits[0].Paths, " "), "/regions/"+region+"/platform/root/kustomization.yaml") {
			t.Fatalf("the commit does not write the root of %s: %q", region, commits[0].Paths)
		}
	}
	// A run after the seed reads no peer: an unreadable follower changes nothing.
	gone := []Peer{{Key: "b", Err: errors.New("unreachable")}}
	ev, err = seedRegions(regionCluster("a", "region-a"), gone, w, "region-b")
	if err != nil || len(ev) != 2 || !strings.HasPrefix(ev[0], "seeded already: ") || !strings.HasPrefix(ev[1], "seeded already: ") {
		t.Fatalf("second run: evidence %q, error %v; want two seeded-already lines", ev, err)
	}
	if n := len(w.Commits()); n != 1 {
		t.Fatalf("%d commits after the second run, want 1", n)
	}
}

// TestSeedRegionsLongNames: a Sovereign name of 60 characters and three
// regions with long names are committed; the summary of the commit has a limit
// of 72 characters, so neither may be part of it.
func TestSeedRegionsLongNames(t *testing.T) {
	long := strings.Repeat("a", 60-len(".example.invalid")) + ".example.invalid"
	regions := []string{"first-region-with-a-long-name", "second-region-with-a-long-name", "third-region-with-a-long-name"}
	cluster := func(key, region string) *fakeCluster {
		c := regionCluster(key, region)
		c.objects["ConfigMap/sovereign-variables"]["data"].(map[string]interface{})["SOVEREIGN_FQDN"] = long
		return c
	}
	w := fake.New()
	defer w.Close()
	peers := []Peer{{Key: "b", Cluster: cluster("b", regions[1])}, {Key: "c", Cluster: cluster("c", regions[2])}}
	_, err := SeedRegions(context.Background(), cluster("a", regions[0]), peers,
		func(string) (gitwrite.Writer, error) { return w, nil }, regions[0], regions[1:], repo)
	if err != nil {
		t.Fatal(err)
	}
	commits := w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits, want one for the three regions", len(commits))
	}
	for _, region := range regions {
		if dir := "clusters/" + long + "/regions/" + region + "/platform/root/"; !strings.Contains(commits[0].Message, dir) {
			t.Fatalf("the commit message is %q: want it to name %s", commits[0].Message, dir)
		}
	}
}

// TestSeedRegionsOnlyTheMissingRoot: the writer's root exists already (a seed
// of one region); the run commits the follower's root alone and names the
// writer's as seeded.
func TestSeedRegionsOnlyTheMissingRoot(t *testing.T) {
	w := fake.New()
	defer w.Close()
	if _, err := seed(regionCluster("a", "region-a"), w); err != nil {
		t.Fatal(err)
	}
	ev, err := seedRegions(regionCluster("a", "region-a"), []Peer{{Key: "b", Cluster: regionCluster("b", "region-b")}}, w, "region-b")
	commits := w.Commits()
	if err != nil || len(commits) != 2 || len(ev) != 7 || ev[0] != "commit "+commits[1].SHA || !strings.HasPrefix(ev[6], "seeded already: "+root) {
		t.Fatalf("error %v, %d commits, evidence %q", err, len(commits), ev)
	}
	for _, p := range commits[1].Paths {
		if !strings.Contains(p, "/regions/region-b/") {
			t.Fatalf("the second commit writes %s, outside the follower's root", p)
		}
	}
}

// brokenAt is a cluster whose read of one object fails, as an API server that
// drops the connection after the ConfigMap was read.
type brokenAt struct {
	*fakeCluster
	kind, name string
}

func (b brokenAt) Get(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]interface{}, error) {
	if kind == b.kind && name == b.name {
		return nil, ops.Transient(errors.New("read: connection reset by peer"))
	}
	return b.fakeCluster.Get(ctx, apiVersion, kind, namespace, name)
}

// TestSeedRegionsFollowerContentUnreadable: the follower's ConfigMap reads,
// its catalogue or a Kustomization does not. The writer region is readable
// and comes first, yet no commit exists: the seed is whole or absent.
func TestSeedRegionsFollowerContentUnreadable(t *testing.T) {
	for _, at := range [][2]string{{"OCIRepository", "catalog"}, {"Kustomization", "bootstrap-kit"}, {"Kustomization", "sovereign-tls"}} {
		t.Run(at[0]+"/"+at[1], func(t *testing.T) {
			w := fake.New()
			defer w.Close()
			follower := brokenAt{fakeCluster: regionCluster("b", "region-b"), kind: at[0], name: at[1]}
			_, err := seedRegions(regionCluster("a", "region-a"), []Peer{{Key: "b", Cluster: follower}}, w, "region-b")
			if err == nil || !strings.HasPrefix(err.Error(), "region region-b: read "+at[0]+" flux-system/"+at[1]+": ") || !errors.Is(err, ops.ErrTransient) {
				t.Fatalf("error = %v, want a transient one naming region-b and %s/%s", err, at[0], at[1])
			}
			if n := len(w.Commits()); n != 0 {
				t.Fatalf("%d commits, want none: the writer region was committed before the follower was read", n)
			}
			if _, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{"region-a"}), repo,
				root+"kustomization.yaml"); !errors.Is(err, gitwrite.ErrNotFound) {
				t.Fatalf("the root of region-a: error %v, want it absent", err)
			}
		})
	}
}

// TestSeedRegionsWriterContentUnreadable: the writer's own catalogue cannot
// be read; the follower is readable. The Job fails naming the writer, and
// neither region's root is committed.
func TestSeedRegionsWriterContentUnreadable(t *testing.T) {
	w := fake.New()
	defer w.Close()
	writer := brokenAt{fakeCluster: regionCluster("a", "region-a"), kind: "OCIRepository", name: "catalog"}
	_, err := seedRegions(writer, []Peer{{Key: "b", Cluster: regionCluster("b", "region-b")}}, w, "region-b")
	if err == nil || !strings.HasPrefix(err.Error(), "region region-a: read OCIRepository flux-system/catalog: ") || !errors.Is(err, ops.ErrTransient) {
		t.Fatalf("error = %v, want a transient one naming region-a and its catalogue", err)
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits, want none: a region was committed without the writer's catalogue", n)
	}
	if _, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{"region-b"}), repo,
		root+"kustomization.yaml"); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("the root of region-b: error %v, want it absent", err)
	}
}

func TestSeedRegionsRefusesAForeignRegion(t *testing.T) {
	w := fake.New()
	defer w.Close()
	foreign := regionCluster("b", "region-b")
	foreign.objects["ConfigMap/sovereign-variables"]["data"].(map[string]interface{})["SOVEREIGN_FQDN"] = "t2.example.invalid"
	_, err := seedRegions(regionCluster("a", "region-a"), []Peer{{Key: "b", Cluster: foreign}}, w, "region-b")
	if err == nil || !strings.Contains(err.Error(), "region b: it belongs to t2.example.invalid") || len(w.Commits()) != 0 {
		t.Fatalf("error = %v, commits %d; want a refusal naming region b and no commit", err, len(w.Commits()))
	}
	unlabelled := regionCluster("b", "")
	_, err = seedRegions(regionCluster("a", "region-a"), []Peer{{Key: "b", Cluster: unlabelled}}, w, "region-b")
	if err == nil || !strings.Contains(err.Error(), "region b: ConfigMap flux-system/sovereign-variables has no value SOVEREIGN_REGION_CANONICAL_LABEL") {
		t.Fatalf("error = %v, want the missing label named", err)
	}
	twice := []Peer{{Key: "b", Cluster: regionCluster("b", "region-b")}, {Key: "c", Cluster: regionCluster("c", "region-b")}}
	_, err = seedRegions(regionCluster("a", "region-a"), twice, w, "region-b")
	if err == nil || !strings.Contains(err.Error(), "region c: two peer kubeconfigs name the region region-b") {
		t.Fatalf("error = %v, want the duplicate named", err)
	}
}

func TestSeedRegionsGitTokenFromSecret(t *testing.T) {
	ctx := context.Background()
	c := &fakeCluster{objects: map[string]map[string]interface{}{
		"Secret/catalyst-gitea-token": {"data": map[string]interface{}{"token": base64.StdEncoding.EncodeToString([]byte("tok"))}},
	}}
	if tok, err := gitToken(ctx, c, "", "catalyst-system/catalyst-gitea-token"); err != nil || tok != "tok" {
		t.Fatalf("token %q, error %v", tok, err)
	}
	if _, err := gitToken(ctx, &fakeCluster{}, "", "catalyst-system/catalyst-gitea-token"); !errors.Is(err, ops.ErrTransient) {
		t.Fatalf("absent Secret: error = %v, want transient", err)
	}
	if _, err := gitToken(ctx, c, "", "catalyst-gitea-token"); err == nil {
		t.Fatal("a Secret without its namespace was accepted")
	}
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("filetok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := gitToken(ctx, c, f, ""); err != nil || tok != "filetok" {
		t.Fatalf("file token %q, error %v", tok, err)
	}
}

// kubeconfigFor writes a kubeconfig of srv to dir/name.
func kubeconfigFor(t *testing.T, dir, name string, srv *httptest.Server, user string) {
	t.Helper()
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	doc := "apiVersion: v1\nkind: Config\ncurrent-context: peer\ncontexts:\n- name: peer\n  context: {cluster: peer, user: peer}\n" +
		"clusters:\n- name: peer\n  cluster: {server: \"" + srv.URL + "\", certificate-authority-data: " + ca + "}\n" +
		"users:\n- name: peer\n  user: " + user + "\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

func variablesHandler(check func(r *http.Request) bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/flux-system/configmaps/sovereign-variables" || !check(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"SOVEREIGN_FQDN":"` + fqdn + `","SOVEREIGN_REGION_CANONICAL_LABEL":"region-b"}}`))
	}
}

func TestKubeconfigTokenPeer(t *testing.T) {
	srv := httptest.NewTLSServer(variablesHandler(func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer peer-token" }))
	defer srv.Close()
	dir := t.TempDir()
	kubeconfigFor(t, dir, "b.yaml", srv, "{token: peer-token}")
	kubeconfigFor(t, dir, "..data", srv, "{token: peer-token}")
	if err := os.WriteFile(filepath.Join(dir, "c.yaml"), []byte("current-context: nowhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kubeconfigFor(t, dir, "d.yaml", srv, "{}")
	peers, err := LoadPeers(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(peers) != 3 || peers[0].Key != "b" || peers[1].Key != "c" || peers[2].Key != "d" {
		t.Fatalf("peers = %+v, want b, c and d (..data skipped)", peers)
	}
	if peers[0].Err != nil {
		t.Fatal(peers[0].Err)
	}
	fq, label, err := variables(context.Background(), peers[0].Cluster, "region b")
	if err != nil || fq != fqdn || label != "region-b" {
		t.Fatalf("read through the kubeconfig: %q %q %v", fq, label, err)
	}
	for _, p := range peers[1:] {
		if p.Err == nil || p.Cluster != nil || !strings.Contains(p.Err.Error(), p.Key+".yaml") {
			t.Fatalf("peer %s: error %v, cluster %v; want an error naming its file and no cluster", p.Key, p.Err, p.Cluster)
		}
	}
	none, err := LoadPeers(filepath.Join(dir, "absent"))
	if err != nil || len(none) != 0 {
		t.Fatalf("absent folder: %v %v, want no peers (one region)", none, err)
	}
}

func TestKubeconfigClientCertificatePeer(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "seed-repo"},
		NotBefore: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(variablesHandler(func(r *http.Request) bool {
		return r.TLS != nil && len(r.TLS.PeerCertificates) == 1 && r.TLS.PeerCertificates[0].Subject.CommonName == "seed-repo" &&
			r.Header.Get("Authorization") == ""
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	enc := func(typ string, b []byte) string {
		return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b}))
	}
	dir := t.TempDir()
	kubeconfigFor(t, dir, "b.yaml", srv, "{client-certificate-data: "+enc("CERTIFICATE", der)+", client-key-data: "+enc("EC PRIVATE KEY", kder)+"}")
	peers, err := LoadPeers(dir)
	if err != nil || len(peers) != 1 || peers[0].Err != nil {
		t.Fatalf("peers %+v, error %v", peers, err)
	}
	if _, label, err := variables(context.Background(), peers[0].Cluster, "region b"); err != nil || label != "region-b" {
		t.Fatalf("read with the client certificate: %q %v", label, err)
	}
}

func TestKubeconfigRefusesPlainHTTP(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	dir := t.TempDir()
	kubeconfigFor(t, dir, "b.yaml", srv, "{token: t}")
	b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "b.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.yaml"), []byte(strings.Replace(string(b), "https://", "http://", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fromKubeconfig(filepath.Join(dir, "b.yaml")); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("error = %v, want plain HTTP refused", err)
	}
}
