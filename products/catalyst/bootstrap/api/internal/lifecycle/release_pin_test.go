package lifecycle

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	gitfake "github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// The version form of PUT /api/v1/sovereign/release (SOV-520).

const (
	pinRegistryAlpha = "registry-alpha.example.test"
	pinRegistryBeta  = "registry-beta.example.test"
	pinBOM           = "openova-io/release/catalyst-bom"
)

// pinKey is a region's SOVEREIGN_REGION_KEY, the name of its kubeconfig in
// the Secret of the follower kubeconfigs.
func pinKey(region string) string { return "hw-" + region + "-rtz-prod" }

// pinDoc is a region's document sovereign-variables with its registry, the
// release keys of C5 and extra keys after REGISTRY_PATH_RELEASE.
func pinDoc(region, scheme, host, extra string) []byte {
	return []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  annotations:\n    catalyst.openova.io/change-id: seed\n" +
		"  name: sovereign-variables\n  namespace: flux-system\ndata:\n  REGISTRY_HOST: " + host + "\n" +
		"  REGISTRY_PATH_RELEASE: openova-io/release\n" + extra + "  REGISTRY_SCHEME: " + scheme + "\n  RELEASE_AUTO: \"false\"\n" +
		"  RELEASE_CHANNEL: stable\n  RELEASE_PUBLIC_KEY_B64: " + pinKeyB64 + "\n  RELEASE_VERSION: \"\"\n  SOVEREIGN_REGION_ID: " + region +
		"\n  SOVEREIGN_REGION_KEY: " + pinKey(region) + "\n")
}

// pinReleasePEM is the release public key every region's document carries;
// the route hands it to the kit's verifier.
const pinReleasePEM = "-----BEGIN PUBLIC KEY-----\nMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE\n-----END PUBLIC KEY-----\n"

var pinKeyB64 = base64.StdEncoding.EncodeToString([]byte(pinReleasePEM))

func pinSeed(region, host string) []byte { return pinDoc(region, "https", host, "") }

var pinHosts = map[string]string{"alpha": pinRegistryAlpha, "beta": pinRegistryBeta}

// catPath is a region's catalogue in the fleet repository.
func catPath(region string) string {
	return "clusters/" + kkFQDN + "/regions/" + region + "/" + CatalogFile
}

// catSeed is a region's catalogue as sovereign-ops seed-repo commits it: the
// OCIRepository flux-system/catalog first boot applied, without its status.
func catSeed(tag, url string) []byte {
	return []byte("apiVersion: source.toolkit.fluxcd.io/v1\nkind: OCIRepository\nmetadata:\n  annotations:\n" +
		"    catalyst.openova.io/change-id: seed\n  labels:\n    app.kubernetes.io/managed-by: flux\n" +
		"  name: catalog\n  namespace: flux-system\nspec:\n  interval: 10m\n  ref:\n    tag: " + tag + "\n  url: " + url + "\n" +
		"  verify:\n    provider: cosign\n    secretRef:\n      name: release-signing-key\n")
}

// pinRoot seeds beside a region's document its catalogue at the tag first
// boot renders for an empty RELEASE_VERSION, and its base Workspace with a
// window open.
func pinRoot(w *gitfake.Writer, region, host string) {
	w.Put(FleetRepo, catPath(region), catSeed("RELEASE_VERSION-is-empty", "oci://"+host+"/openova-io/release/catalyst-kit"))
	w.Put(FleetRepo, winPath(region), winSeed(true))
}

// pinWriter seeds the documents of the regions alpha and beta, each naming
// its own registry, with their catalogues and open windows.
func pinWriter(t *testing.T) *gitfake.Writer {
	w := gitfake.New()
	t.Cleanup(w.Close)
	for region, host := range pinHosts {
		w.Put(FleetRepo, kkPath(region), pinSeed(region, host))
		pinRoot(w, region, host)
	}
	return w
}

// running is the ConfigMap flux-system/sovereign-release of a Sovereign that
// runs version.
func running(version string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "sovereign-release", Namespace: "flux-system"},
		Data: map[string]string{"RELEASE_RUNNING_VERSION": version}}
}

// regionVariables is the ConfigMap flux-system/sovereign-variables of the
// cluster of the region key.
func regionVariables(key string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "sovereign-variables", Namespace: "flux-system"},
		Data: map[string]string{"SOVEREIGN_REGION_KEY": key}}
}

// pullSecret is a pull Secret of flux-system with a login user:password per
// registry host.
func pullSecret(name string, logins map[string]string) *corev1.Secret {
	auths := map[string]map[string]string{}
	for host, login := range logins {
		user, password, _ := strings.Cut(login, ":")
		auths[host] = map[string]string{"username": user, "password": password}
	}
	raw, _ := json.Marshal(map[string]any{"auths": auths})
	return rawPull(name, string(raw))
}

func rawPull(name, raw string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "flux-system"}, Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(raw)}}
}

// chainSecret is the Secret flux-system/cutover-harbor-ca holding chain.
func chainSecret(chain []byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cutover-harbor-ca", Namespace: "flux-system"},
		Data: map[string][]byte{"ca.crt": chain}}
}

// kubeconfigs is the Secret of the follower kubeconfigs with one for each
// region, read back by followers.
func kubeconfigs(regions ...string) *corev1.Secret {
	data := map[string][]byte{}
	for _, r := range regions {
		data[pinKey(r)+".yaml"] = []byte("kubeconfig of " + r)
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secondaryKubeconfigs, Namespace: testNS}, Data: data}
}

// pinCluster is the API's own cluster, the one of region alpha with the
// kubeconfig of beta, holding objs; an object of objs replaces the default
// of its name.
func pinCluster(objs ...runtime.Object) *fake.Clientset {
	given := map[string]bool{}
	for _, o := range objs {
		given[o.(metav1.Object).GetName()] = true
	}
	for _, d := range []runtime.Object{regionVariables(pinKey("alpha")), kubeconfigs("beta")} {
		if !given[d.(metav1.Object).GetName()] {
			objs = append(objs, d)
		}
	}
	return fake.NewSimpleClientset(objs...)
}

// pinChain is a PEM chain that trusts every httptest TLS server.
var pinChain = sync.OnceValue(func() []byte {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
})

// followerCluster is region beta's cluster holding objs, by default its pull
// Secret with the login of its registry and the chain.
func followerCluster(objs []runtime.Object) *fake.Clientset {
	if objs == nil {
		objs = []runtime.Object{pullSecret("ghcr-pull", map[string]string{pinRegistryBeta: "robot-beta:pw-beta"}), chainSecret(pinChain())}
	}
	return fake.NewSimpleClientset(objs...)
}

// followers is followerClients over the clusters of kubeconfigs.
func followers(clusters map[string]kubernetes.Interface) func([]byte) (kubernetes.Interface, error) {
	return func(kubeconfig []byte) (kubernetes.Interface, error) {
		region, ok := strings.CutPrefix(string(kubeconfig), "kubeconfig of ")
		if cs, found := clusters[region]; ok && found {
			return cs, nil
		}
		return nil, fmt.Errorf("no cluster at %q", kubeconfig)
	}
}

// failGet makes a read of the Secret name fail as an API server does.
func failGet(name string) func(*fake.Clientset) {
	return func(cs *fake.Clientset) {
		cs.PrependReactor("get", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if a.(k8stesting.GetAction).GetName() != name {
				return false, nil, nil
			}
			return true, nil, errors.New("etcdserver: request timed out")
		})
	}
}

// bomCall is a registry check: the login is user:password and chain whether
// a chain was given.
type bomCall struct {
	scheme, host, login, repo, tag string
	chain                          bool
}

// pinRoute is the route on the fleet repository g and the cluster cs, with
// region beta's cluster followerCluster(nil). The registry of each host in
// held holds the tags of catalyst-bom listed there; any other host cannot be
// read. Every check is recorded in calls.
func pinRoute(g releaseGit, cs kubernetes.Interface, held map[string][]string, calls *[]bomCall) *ReleaseRoute {
	rt := route(cs, nil)
	rt.Git, rt.FQDN = g, kkFQDN
	rt.bomPresent = func(_ context.Context, scheme, host, repo, tag string, login registryLogin) (bool, error) {
		*calls = append(*calls, bomCall{scheme, host, login.user + ":" + login.password, repo, tag, len(login.chain) > 0})
		tags, ok := held[host]
		if !ok {
			return false, fmt.Errorf("dial tcp: lookup %s: no such host", host)
		}
		return repo == pinBOM && slices.Contains(tags, tag), nil
	}
	rt.followerClients = followers(map[string]kubernetes.Interface{"beta": followerCluster(nil)})
	rt.kitVerified = signedKits
	return rt
}

// signedKits is a verifier for which every kit verifies.
func signedKits(context.Context, string, string, string, string, registryLogin, []byte) error {
	return nil
}

func bothHold(tags ...string) map[string][]string {
	return map[string][]string{pinRegistryAlpha: tags, pinRegistryBeta: tags}
}

func TestReleasePinCommitsEveryRegion(t *testing.T) {
	t.Parallel()
	w := pinWriter(t)
	var calls []bomCall
	cs := pinCluster(running("2.2.0"), pullSecret("ghcr-pull", map[string]string{pinRegistryAlpha: "robot-alpha:pw-alpha"}))
	rt := pinRoute(w, cs, bothHold("2.3.0"), &calls)
	rec := put(t, rt, admin, `{"version":"2.3.0","channel":"edge","auto":true}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	commits := w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits, want 1", len(commits))
	}
	c := commits[0]
	if want := []string{kkPath("alpha"), kkPath("beta"), catPath("alpha"), catPath("beta")}; !reflect.DeepEqual(c.Paths, want) {
		t.Fatalf("commit paths %v, want %v", c.Paths, want)
	}
	if c.Author.Email != admin.Email || !strings.HasPrefix(c.Message, "release: set RELEASE_VERSION, RELEASE_CHANNEL, RELEASE_AUTO\n") {
		t.Fatalf("author %v, message %q", c.Author, c.Message)
	}
	var resp struct {
		Commit string   `json:"commit"`
		Paths  []string `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Commit != c.SHA || !reflect.DeepEqual(resp.Paths, c.Paths) {
		t.Fatalf("response %s (%v), want commit %s and paths %v", rec.Body, err, c.SHA, c.Paths)
	}
	for region, host := range pinHosts {
		data, changeID := kkData(t, w, region)
		want := map[string]string{"REGISTRY_HOST": host, "REGISTRY_PATH_RELEASE": "openova-io/release", "REGISTRY_SCHEME": "https",
			"RELEASE_AUTO": "true", "RELEASE_CHANNEL": "edge", "RELEASE_PUBLIC_KEY_B64": pinKeyB64, "RELEASE_VERSION": "2.3.0", "SOVEREIGN_REGION_ID": region, "SOVEREIGN_REGION_KEY": pinKey(region)}
		if !reflect.DeepEqual(data, want) {
			t.Fatalf("%s data %v, want %v", region, data, want)
		}
		if changeID == "seed" || !strings.Contains(c.Message, "\nChange-Id: "+changeID+"\n") {
			t.Fatalf("%s change-id %q is not the Change-Id of the commit:\n%s", region, changeID, c.Message)
		}
	}
	// Each region's own registry, the one its document names, was asked: alpha's
	// with the login of this cluster's pull Secret, beta's with the login and the
	// chain of beta's cluster.
	wantCalls := []bomCall{{"https", pinRegistryAlpha, "robot-alpha:pw-alpha", pinBOM, "2.3.0", false},
		{"https", pinRegistryBeta, "robot-beta:pw-beta", pinBOM, "2.3.0", true}}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("registry checks %v, want %v", calls, wantCalls)
	}
}

// A version equal to the running release, or any release on a Sovereign that
// runs none, is committed.
func TestReleasePinEqualOrFirstVersion(t *testing.T) {
	t.Parallel()
	for name, objs := range map[string][]runtime.Object{"equal": {running("2.3.0")}, "no release": nil} {
		t.Run(name, func(t *testing.T) {
			w := pinWriter(t)
			var calls []bomCall
			rec := put(t, pinRoute(w, pinCluster(objs...), bothHold("2.3.0"), &calls), admin, `{"version":"2.3.0"}`)
			if rec.Code != http.StatusAccepted || len(w.Commits()) != 1 {
				t.Fatalf("status %d body %s, %d commits; want 202 and one commit", rec.Code, rec.Body, len(w.Commits()))
			}
			if data, _ := kkData(t, w, "beta"); data["RELEASE_VERSION"] != "2.3.0" || data["RELEASE_CHANNEL"] != "stable" {
				t.Fatalf("beta data %v", data)
			}
		})
	}
}

// Two regions on two registries, each opening only to its own robot: each is
// read with the login of its own region's cluster, through the production
// probe, whatever the other cluster holds for that host.
func TestReleasePinReadsEachRegistryWithItsRegionsLogin(t *testing.T) {
	t.Parallel()
	for name, named := range map[string]bool{"default pull Secret": false, "named pull Secret": true} {
		t.Run(name, func(t *testing.T) {
			a := &bomRegistry{held: []string{"2.3.0"}, token: "pull-a", login: "robot-a:pw-a"}
			b := &bomRegistry{held: []string{"2.3.0"}, token: "pull-b", login: "robot-b:pw-b"}
			hostA, hostB := strings.TrimPrefix(a.serve(t).URL, "http://"), strings.TrimPrefix(b.serve(t).URL, "http://")
			betaPull, extra := "ghcr-pull", ""
			var follower []runtime.Object
			if named {
				betaPull, extra = "harbor-pull", "  REGISTRY_PULL_SECRET: harbor-pull\n"
				follower = append(follower, pullSecret("ghcr-pull", map[string]string{hostB: "robot-a:pw-a"}))
			}
			follower = append(follower, pullSecret(betaPull, map[string]string{hostA: "robot-a:pw-a", hostB: "robot-b:pw-b"}))
			w := gitfake.New()
			t.Cleanup(w.Close)
			w.Put(FleetRepo, kkPath("alpha"), pinDoc("alpha", "http", hostA, ""))
			w.Put(FleetRepo, kkPath("beta"), pinDoc("beta", "http", hostB, extra))
			pinRoot(w, "alpha", hostA)
			pinRoot(w, "beta", hostB)
			// This cluster's pull Secret holds alpha's robot for both hosts.
			rt := route(pinCluster(pullSecret("ghcr-pull", map[string]string{hostA: "robot-a:pw-a", hostB: "robot-a:pw-a"})), nil)
			rt.Git, rt.FQDN, rt.bomPresent, rt.kitVerified = w, kkFQDN, probeBOM, signedKits
			rt.followerClients = followers(map[string]kubernetes.Interface{"beta": followerCluster(follower)})
			rec := put(t, rt, admin, `{"version":"2.3.0"}`)
			if rec.Code != http.StatusAccepted || len(w.Commits()) != 1 || len(a.asked) != 1 || len(b.asked) != 1 {
				t.Fatalf("status %d body %s, %d commits, %d and %d token requests; want 202, one commit, one each",
					rec.Code, rec.Body, len(w.Commits()), len(a.asked), len(b.asked))
			}
		})
	}
}

// Regions on one registry make one read, with this cluster's login when this
// cluster's region is among them, whichever document comes first.
func TestReleasePinOneRegistryOneRead(t *testing.T) {
	t.Parallel()
	for _, own := range []string{"alpha", "beta"} {
		t.Run(own, func(t *testing.T) {
			read := func(t *testing.T, held map[string][]string) (*httptest.ResponseRecorder, *gitfake.Writer, []bomCall) {
				w := gitfake.New()
				t.Cleanup(w.Close)
				for _, region := range []string{"alpha", "beta"} {
					w.Put(FleetRepo, kkPath(region), pinSeed(region, pinRegistryAlpha))
					pinRoot(w, region, pinRegistryAlpha)
				}
				var calls []bomCall
				cs := pinCluster(regionVariables(pinKey(own)), pullSecret("ghcr-pull", map[string]string{pinRegistryAlpha: "robot-" + own + ":pw"}))
				rt := pinRoute(w, cs, held, &calls)
				rt.followerClients = func([]byte) (kubernetes.Interface, error) { return nil, errors.New("no follower is read in this test") }
				return put(t, rt, admin, `{"version":"2.3.0"}`), w, calls
			}
			rec, w, calls := read(t, bothHold("2.3.0"))
			if rec.Code != http.StatusAccepted || len(w.Commits()) != 1 {
				t.Fatalf("status %d body %s, %d commits; want 202 and one commit", rec.Code, rec.Body, len(w.Commits()))
			}
			if want := []bomCall{{"https", pinRegistryAlpha, "robot-" + own + ":pw", pinBOM, "2.3.0", false}}; !reflect.DeepEqual(calls, want) {
				t.Fatalf("registry checks %v, want %v", calls, want)
			}
			rec, w, _ = read(t, map[string][]string{pinRegistryAlpha: {"2.2.0"}})
			want := "region alpha, region beta: the registry " + pinRegistryAlpha + " holds no " + pinBOM + ":2.3.0"
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), want) || len(w.Commits()) != 0 {
				t.Fatalf("status %d body %s, %d commits; want 409 naming %q", rec.Code, rec.Body, len(w.Commits()), want)
			}
		})
	}
}

// Without a version the route reads neither the cluster nor a registry.
func TestReleasePinChannelAlone(t *testing.T) {
	t.Parallel()
	w := pinWriter(t)
	var calls []bomCall
	rt := pinRoute(w, nil, nil, &calls)
	rt.clients = func() (kubernetes.Interface, error) { return nil, errors.New("no cluster in this test") }
	rec := put(t, rt, admin, `{"channel":"candidate","auto":false}`)
	if rec.Code != http.StatusAccepted || len(w.Commits()) != 1 || len(calls) != 0 {
		t.Fatalf("status %d body %s, %d commits, %d registry checks; want 202, one commit, none", rec.Code, rec.Body, len(w.Commits()), len(calls))
	}
	if !strings.HasPrefix(w.Commits()[0].Message, "release: set RELEASE_CHANNEL, RELEASE_AUTO\n") {
		t.Fatalf("message %q", w.Commits()[0].Message)
	}
	if data, _ := kkData(t, w, "alpha"); data["RELEASE_CHANNEL"] != "candidate" || data["RELEASE_AUTO"] != "false" || data["RELEASE_VERSION"] != "" {
		t.Fatalf("alpha data %v", data)
	}
}

func TestReleasePinSameValuesMakeNoCommit(t *testing.T) {
	t.Parallel()
	w := pinWriter(t)
	var calls []bomCall
	rec := put(t, pinRoute(w, nil, nil, &calls), admin, `{"channel":"stable","auto":false}`)
	if rec.Code != http.StatusAccepted || len(w.Commits()) != 0 {
		t.Fatalf("status %d body %s, %d commits; want 202 and no commit", rec.Code, rec.Body, len(w.Commits()))
	}
}

// Every refusal answers its code and error, makes its count of registry
// checks, and commits nothing.
func TestReleasePinRefusals(t *testing.T) {
	t.Parallel()
	viewer := &auth.Claims{Email: "viewer@example.test", Tier: "member"}
	betaDoc := func(old, repl string) func(w *gitfake.Writer) {
		return func(w *gitfake.Writer) {
			w.Put(FleetRepo, kkPath("beta"), []byte(strings.Replace(string(pinSeed("beta", pinRegistryBeta)), old, repl, 1)))
		}
	}
	notTheDocument := kkPath("beta") + ": not the ConfigMap sovereign-variables"
	kubeconfigsOf := "the Secret " + testNS + "/" + secondaryKubeconfigs
	cases := []struct {
		name, body           string
		claims               *auth.Claims
		objs                 []runtime.Object
		bare                 bool // the cluster holds objs only, not pinCluster's defaults
		follower             []runtime.Object
		followerErr          bool
		held                 map[string][]string
		prep                 func(w *gitfake.Writer)
		prepOwn, prepFollow  func(*fake.Clientset)
		clientsDown, noGit   bool
		code, probes         int
		errCode, want, never string
	}{
		{name: "no session", body: `{"version":"2.3.0"}`, code: 403, errCode: "forbidden"},
		{name: "not a sovereign-admin", body: `{"version":"2.3.0"}`, claims: viewer, code: 403, errCode: "forbidden"},
		{name: "unknown field", body: `{"version":"2.3.0","force":true}`, code: 400, errCode: "bad-body"},
		{name: "two documents", body: `{"auto":true}{"auto":false}`, code: 400, errCode: "bad-body"},
		{name: "a candidate id", body: `{"version":"` + testCandidate + `"}`, code: 400, errCode: "bad-version", want: "region alpha was not installed from the candidates (its document holds no CATALOG_URL)"},
		{name: "not a version", body: `{"version":"latest"}`, code: 400, errCode: "bad-version"},
		{name: "a v prefix", body: `{"version":"v2.3.0"}`, code: 400, errCode: "bad-version"},
		{name: "an empty version", body: `{"version":""}`, code: 400, errCode: "bad-version"},
		{name: "unknown channel", body: `{"channel":"beta"}`, code: 400, errCode: "bad-channel"},
		{name: "auto not a bool", body: `{"auto":"yes"}`, code: 400, errCode: "bad-body"},
		{name: "only nulls", body: `{"version":null,"channel":null}`, code: 400, errCode: "nothing-to-set"},
		{name: "git not configured", body: `{"auto":true}`, noGit: true, code: 503, errCode: "git-not-configured"},
		{name: "cluster unreachable", body: `{"version":"2.3.0"}`, clientsDown: true, held: bothHold("2.3.0"), code: 503, errCode: "cluster-unreachable"},
		{name: "running release without value", body: `{"version":"2.3.0"}`, objs: []runtime.Object{running(" ")}, held: bothHold("2.3.0"), code: 503, errCode: "release-not-read"},
		{name: "running release of neither form", body: `{"version":"2.3.0"}`, objs: []runtime.Object{running("main")}, held: bothHold("2.3.0"), code: 503, errCode: "release-not-read"},
		{name: "running a candidate", body: `{"version":"2.3.0"}`, objs: []runtime.Object{running(testCandidate)}, held: bothHold("2.3.0"), code: 409, errCode: "running-candidate"},
		{name: "lower version", body: `{"version":"2.2.9"}`, objs: []runtime.Object{running("2.3.0")}, held: bothHold("2.2.9"), code: 409, errCode: "release-older", want: "2.2.9 is lower than the release 2.3.0"},
		{name: "pre-release of the running version", body: `{"version":"2.3.0-rc.1"}`, objs: []runtime.Object{running("2.3.0")}, held: bothHold("2.3.0-rc.1"), code: 409, errCode: "release-older"},
		{name: "not copied in one region", body: `{"version":"2.4.0"}`, objs: []runtime.Object{running("2.3.0")}, probes: 2,
			held: map[string][]string{pinRegistryAlpha: {"2.4.0"}, pinRegistryBeta: {"2.3.0"}}, code: 409, errCode: "release-not-copied", want: "region beta: the registry " + pinRegistryBeta},
		{name: "registry unreadable", body: `{"version":"2.4.0"}`, objs: []runtime.Object{running("2.3.0")}, probes: 2,
			held: map[string][]string{pinRegistryAlpha: {"2.4.0"}}, code: 502, errCode: "registry-unreadable",
			want: "region beta: whether " + pinRegistryBeta + "/" + pinBOM + ":2.4.0 is copied cannot be read: dial tcp", never: "holds no login"},
		{name: "registry unreadable without a login", body: `{"version":"2.4.0"}`, probes: 1, held: map[string][]string{pinRegistryBeta: {"2.4.0"}}, code: 502, errCode: "registry-unreadable",
			want: "region alpha: whether " + pinRegistryAlpha + "/" + pinBOM + ":2.4.0 is copied cannot be read: dial tcp: lookup " + pinRegistryAlpha +
				": no such host (the Secret flux-system/ghcr-pull holds no login for " + pinRegistryAlpha + " in this cluster, so it was read without one)"},
		{name: "no ConfigMap of the region", body: `{"version":"2.4.0"}`, bare: true, objs: []runtime.Object{kubeconfigs("beta")}, held: bothHold("2.4.0"),
			code: 503, errCode: "region-unknown", want: "read the ConfigMap flux-system/sovereign-variables"},
		{name: "a ConfigMap of the region without its key", body: `{"version":"2.4.0"}`, objs: []runtime.Object{regionVariables(" ")}, held: bothHold("2.4.0"),
			code: 503, errCode: "region-unknown", want: "the ConfigMap flux-system/sovereign-variables names no SOVEREIGN_REGION_KEY"},
		{name: "document without its registry", body: `{"version":"2.4.0"}`, held: bothHold("2.4.0"), code: 409, errCode: "bad-document", want: "REGISTRY_HOST",
			prep: betaDoc("  REGISTRY_HOST: "+pinRegistryBeta+"\n", "")},
		{name: "document without its region key", body: `{"version":"2.4.0"}`, held: bothHold("2.4.0"), code: 409, errCode: "bad-document",
			want: kkPath("beta") + " holds no SOVEREIGN_REGION_KEY, so how region beta reads its registry is not known", prep: betaDoc("  SOVEREIGN_REGION_KEY: "+pinKey("beta")+"\n", "")},
		{name: "document of another apiVersion", body: `{"version":"2.4.0"}`, held: bothHold("2.4.0"), code: 409, errCode: "bad-document", want: notTheDocument,
			prep: betaDoc("apiVersion: v1\n", "apiVersion: v2\n")},
		{name: "document of another kind", body: `{"version":"2.4.0"}`, held: bothHold("2.4.0"), code: 409, errCode: "bad-document", want: notTheDocument,
			prep: betaDoc("kind: ConfigMap\n", "kind: Secret\n")},
		{name: "document of another name", body: `{"version":"2.4.0"}`, held: bothHold("2.4.0"), code: 409, errCode: "bad-document", want: notTheDocument,
			prep: betaDoc("  name: sovereign-variables\n", "  name: sovereign-settings\n")},
		{name: "document not YAML", body: `{"version":"2.4.0"}`, held: bothHold("2.4.0"), code: 409, errCode: "bad-document", want: kkPath("beta") + ": not YAML of a ConfigMap",
			prep: func(w *gitfake.Writer) { w.Put(FleetRepo, kkPath("beta"), []byte("data: {\n")) }},
		{name: "no Secret of the follower kubeconfigs", body: `{"version":"2.4.0"}`, bare: true, objs: []runtime.Object{regionVariables(pinKey("alpha"))}, held: bothHold("2.4.0"), probes: 1,
			code: 502, errCode: "follower-kubeconfig-missing", want: "region beta: " + kubeconfigsOf + " holds no kubeconfig " + pinKey("beta") + ".yaml, so the login of its registry " + pinRegistryBeta + " cannot be read"},
		{name: "no kubeconfig of the region", body: `{"version":"2.4.0"}`, objs: []runtime.Object{kubeconfigs("gamma")}, held: bothHold("2.4.0"), probes: 1,
			code: 502, errCode: "follower-kubeconfig-missing", want: "region beta: " + kubeconfigsOf + " holds no kubeconfig " + pinKey("beta") + ".yaml"},
		{name: "a kubeconfig that builds no client", body: `{"version":"2.4.0"}`, followerErr: true, held: bothHold("2.4.0"), probes: 1,
			code: 502, errCode: "follower-kubeconfig-missing", want: "region beta: its kubeconfig " + pinKey("beta") + ".yaml of the Secret " + testNS + "/" + secondaryKubeconfigs + " builds no client"},
		{name: "the follower kubeconfigs unread", body: `{"version":"2.4.0"}`, prepOwn: failGet(secondaryKubeconfigs), held: bothHold("2.4.0"), probes: 1,
			code: 502, errCode: "registry-login-unread", want: "region beta: read " + kubeconfigsOf + ": etcdserver: request timed out"},
		{name: "this cluster's pull Secret unread", body: `{"version":"2.4.0"}`, prepOwn: failGet("ghcr-pull"), held: bothHold("2.4.0"),
			code: 502, errCode: "registry-login-unread", want: "region alpha: read the Secret flux-system/ghcr-pull: etcdserver: request timed out"},
		{name: "the follower's pull Secret unread", body: `{"version":"2.4.0"}`, prepFollow: failGet("ghcr-pull"), held: bothHold("2.4.0"), probes: 1,
			code: 502, errCode: "registry-login-unread", want: "region beta: read the Secret flux-system/ghcr-pull: etcdserver: request timed out"},
		{name: "the follower's chain unread", body: `{"version":"2.4.0"}`, prepFollow: failGet("cutover-harbor-ca"), held: bothHold("2.4.0"), probes: 1,
			code: 502, errCode: "registry-login-unread", want: "region beta: read the Secret flux-system/cutover-harbor-ca: etcdserver: request timed out"},
		{name: "a pull Secret that is no configuration", body: `{"version":"2.4.0"}`, follower: []runtime.Object{rawPull("ghcr-pull", "{")}, held: bothHold("2.4.0"), probes: 1,
			code: 502, errCode: "registry-login-unread", want: "region beta: the Secret flux-system/ghcr-pull holds no registry configuration"},
		{name: "a chain without a certificate", body: `{"version":"2.4.0"}`, held: bothHold("2.4.0"), probes: 1,
			follower: []runtime.Object{pullSecret("ghcr-pull", map[string]string{pinRegistryBeta: "robot-beta:pw-beta"}), chainSecret([]byte("not a certificate"))},
			code:     502, errCode: "registry-login-unread", want: "region beta: the Secret flux-system/cutover-harbor-ca holds no PEM certificate in ca.crt"},
		{name: "no pull Secret in the follower", body: `{"version":"2.4.0"}`, follower: []runtime.Object{}, held: bothHold("2.4.0"), probes: 1,
			code: 502, errCode: "registry-login-missing", want: "region beta: the Secret flux-system/ghcr-pull of its cluster holds no login for " + pinRegistryBeta},
		{name: "the follower's login of another registry", body: `{"version":"2.4.0"}`, held: bothHold("2.4.0"), probes: 1,
			follower: []runtime.Object{pullSecret("ghcr-pull", map[string]string{pinRegistryAlpha: "robot-beta:pw-beta"})},
			code:     502, errCode: "registry-login-missing", want: "region beta: the Secret flux-system/ghcr-pull of its cluster holds no login for " + pinRegistryBeta},
		{name: "the region's own pull Secret", body: `{"version":"2.4.0"}`, held: bothHold("2.4.0"), probes: 1,
			prep: betaDoc("  REGISTRY_PATH_RELEASE: openova-io/release\n", "  REGISTRY_PATH_RELEASE: openova-io/release\n  REGISTRY_PULL_SECRET: harbor-pull\n"),
			code: 502, errCode: "registry-login-missing", want: "region beta: the Secret flux-system/harbor-pull of its cluster holds no login for " + pinRegistryBeta},
		{name: "not the document", body: `{"auto":true}`, code: 409, errCode: "bad-document",
			prep: func(w *gitfake.Writer) { w.Put(FleetRepo, kkPath("beta"), []byte("apiVersion: v1\nkind: Secret\n")) }},
		{name: "region not seeded", body: `{"auto":true}`, code: 409, errCode: "region-not-seeded",
			prep: func(w *gitfake.Writer) {
				w.Put(FleetRepo, "clusters/"+kkFQDN+"/regions/gamma/platform/policy/mode.yaml", []byte("kind: ConfigMap\n"))
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := pinWriter(t)
			if tc.prep != nil {
				tc.prep(w)
			}
			before := map[string]string{"alpha": kkRaw(t, w, "alpha"), "beta": kkRaw(t, w, "beta")}
			own := fake.NewSimpleClientset(tc.objs...)
			if !tc.bare {
				own = pinCluster(tc.objs...)
			}
			if tc.prepOwn != nil {
				tc.prepOwn(own)
			}
			follower := followerCluster(tc.follower)
			if tc.prepFollow != nil {
				tc.prepFollow(follower)
			}
			var calls []bomCall
			rt := pinRoute(w, own, tc.held, &calls)
			rt.followerClients = followers(map[string]kubernetes.Interface{"beta": follower})
			if tc.followerErr {
				rt.followerClients = func([]byte) (kubernetes.Interface, error) { return nil, errors.New("no server in the kubeconfig") }
			}
			if tc.clientsDown {
				rt.clients = func() (kubernetes.Interface, error) { return nil, errors.New("no in-cluster config") }
			}
			if tc.noGit {
				rt.Git = nil
			}
			claims := tc.claims
			if claims == nil && tc.errCode != "forbidden" {
				claims = admin
			}
			rec := put(t, rt, claims, tc.body)
			var got map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != tc.code || got["error"] != tc.errCode || !strings.Contains(got["detail"], tc.want) {
				t.Fatalf("status %d body %s, want %d error %q naming %q", rec.Code, rec.Body, tc.code, tc.errCode, tc.want)
			}
			if tc.never != "" && strings.Contains(got["detail"], tc.never) {
				t.Fatalf("detail %q names %q", got["detail"], tc.never)
			}
			if len(calls) != tc.probes {
				t.Fatalf("%d registry checks %v, want %d", len(calls), calls, tc.probes)
			}
			if c := w.Commits(); len(c) != 0 {
				t.Fatalf("%d commits after a refusal", len(c))
			}
			for region, raw := range before {
				if now := kkRaw(t, w, region); now != raw {
					t.Fatalf("%s changed after a refusal:\n%s", region, now)
				}
			}
		})
	}
}

func TestReleasePinNoRegion(t *testing.T) {
	t.Parallel()
	w := gitfake.New()
	t.Cleanup(w.Close)
	w.Put(FleetRepo, "clusters/"+kkFQDN+"/regions/README.md", []byte("no region yet\n"))
	var calls []bomCall
	rec := put(t, pinRoute(w, nil, nil, &calls), admin, `{"auto":true}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"no-region"`) || len(w.Commits()) != 0 {
		t.Fatalf("status %d body %s, %d commits; want 409 no-region and no commit", rec.Code, rec.Body, len(w.Commits()))
	}
}

func TestReleasePinGitUnreachable(t *testing.T) {
	t.Parallel()
	var calls []bomCall
	rec := put(t, pinRoute(downRelease{}, nil, nil, &calls), admin, `{"auto":true}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"git-unavailable"`) {
		t.Fatalf("status %d body %s, want 503 git-unavailable", rec.Code, rec.Body)
	}
}

// downRelease is a fleet repository that cannot be reached for any read.
type downRelease struct{ downWriter }

func (downRelease) LastCommit(context.Context, gitwrite.Scope, gitwrite.Repo, string) (string, error) {
	return "", gitwrite.ErrUnavailable
}

// The body chooses the form: candidate makes it the candidate form, whatever
// else it holds.
func TestReleasePinFormIsChosenByTheBody(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		`{"version":"2.3.0"}`:                 true,
		`{"channel":"edge"}`:                  true,
		`{"auto":false}`:                      true,
		`{"version":null}`:                    true,
		`{"candidate":"x","version":"2.3.0"}`: false,
		`{"candidate":"x"}`:                   false,
		`{"dryRun":true}`:                     false,
		`{}`:                                  false,
		`["version"]`:                         false,
		`not json`:                            false,
		`{"version":"2.3.0"`:                  false,
		`{"credential":{"version":"x"},"region":"a"}`: false,
	}
	for body, want := range cases {
		if got := pinForm([]byte(body)); got != want {
			t.Errorf("pinForm(%s) = %v, want %v", body, got, want)
		}
	}
	// A candidate body that also names a version is the candidate form, which
	// refuses the unknown field.
	w := pinWriter(t)
	var calls []bomCall
	rec := put(t, pinRoute(w, fake.NewSimpleClientset(installed(false, false)...), bothHold("2.3.0"), &calls), admin,
		`{"candidate":"`+testCandidate+`","version":"2.3.0"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"bad-body"`) || len(w.Commits()) != 0 {
		t.Fatalf("status %d body %s, %d commits; want 400 bad-body of the candidate form", rec.Code, rec.Body, len(w.Commits()))
	}
}

func TestCompareRelease(t *testing.T) {
	t.Parallel()
	// Each version is lower than the next, as semantic versioning orders them.
	ladder := []string{"0.9.99", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2",
		"1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.9", "1.0.10", "1.2.0", "2.0.0", "10.0.0", "99999999999999999999.0.0"}
	for i := range ladder {
		for j := range ladder {
			if got, want := compareRelease(ladder[i], ladder[j]), cmpIndex(i, j); got != want {
				t.Errorf("compareRelease(%s, %s) = %d, want %d", ladder[i], ladder[j], got, want)
			}
		}
	}
	for _, eq := range [][2]string{{"01.0.0", "1.0.0"}, {"1.0.0-rc.01", "1.0.0-rc.1"}} {
		if got := compareRelease(eq[0], eq[1]); got != 0 {
			t.Errorf("compareRelease(%s, %s) = %d, want 0", eq[0], eq[1], got)
		}
	}
}

func cmpIndex(i, j int) int {
	switch {
	case i < j:
		return -1
	case i > j:
		return 1
	}
	return 0
}

// bomRegistry serves the tags of catalyst-bom it holds behind a Bearer
// challenge. With login (user:password) its project is private: its realm
// answers a request without that login with a token that does not open it.
type bomRegistry struct {
	held        []string
	realm       string // "" is the server's own /token
	tokenCode   int
	token       string
	login       string
	tls         bool // serve HTTPS with the server's own certificate
	noChallenge bool
	status      int // the answer to every manifest read, when not 0
	asked       []string
}

func (g *bomRegistry) serve(t *testing.T) *httptest.Server {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			g.asked = append(g.asked, r.URL.RawQuery)
			if g.tokenCode != 0 {
				w.WriteHeader(g.tokenCode)
				return
			}
			token := g.token
			if user, password, _ := r.BasicAuth(); g.login != "" && user+":"+password != g.login {
				token = "anonymous"
			}
			_, _ = fmt.Fprintf(w, `{"access_token":%q}`, token)
			return
		}
		repo, tag, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
		switch {
		case r.Method != http.MethodHead || !ok || !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json"):
			w.WriteHeader(http.StatusBadRequest)
		case g.status != 0:
			w.WriteHeader(g.status)
		case r.Header.Get("Authorization") != "Bearer "+g.token || g.token == "":
			if !g.noChallenge {
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+g.realm+`",service="registry.test",scope="repository:`+repo+`:pull"`)
			}
			w.WriteHeader(http.StatusUnauthorized)
		case repo == pinBOM && slices.Contains(g.held, tag):
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	start := httptest.NewServer
	if g.tls {
		start = httptest.NewTLSServer
	}
	srv := start(h)
	t.Cleanup(srv.Close)
	if g.realm == "" {
		g.realm = srv.URL + "/token"
	}
	return srv
}

func TestManifestProbe(t *testing.T) {
	t.Parallel()
	p := manifestProbe{client: &http.Client{}}
	ctx := context.Background()
	host := func(srv *httptest.Server) string { return strings.TrimPrefix(srv.URL, "http://") }

	// A private project, as the Sovereign's Harbor keeps the release.
	robot := manifestProbe{client: &http.Client{}, user: "robot", password: "pw"}
	g := &bomRegistry{held: []string{"2.3.0"}, token: "robot-pull", login: "robot:pw"}
	srv := g.serve(t)
	if ok, err := robot.present(ctx, "http", host(srv), pinBOM, "2.3.0"); !ok || err != nil {
		t.Fatalf("present 2.3.0: %v %v, want true", ok, err)
	}
	if want := "scope=repository%3A" + strings.ReplaceAll(pinBOM, "/", "%2F") + "%3Apull&service=registry.test"; len(g.asked) != 1 || g.asked[0] != want {
		t.Fatalf("token asked with %v, want %q", g.asked, want)
	}
	// Without the login its token does not open the project: an error, no verdict.
	if ok, err := p.present(ctx, "http", host(srv), pinBOM, "2.3.0"); ok || err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("present 2.3.0 without the login: %v %v, want an error of HTTP 401", ok, err)
	}
	if ok, err := robot.present(ctx, "http", host(srv), pinBOM, "2.4.0"); ok || err != nil {
		t.Fatalf("present 2.4.0: %v %v, want false and no error", ok, err)
	}

	failures := map[string]*bomRegistry{
		"server error":           {status: http.StatusInternalServerError, token: "t"},
		"token refused":          {tokenCode: http.StatusForbidden, token: "t"},
		"empty token":            {token: ""},
		"no challenge":           {noChallenge: true, token: "t"},
		"realm not http":         {realm: "file:///etc/token", token: "t"},
		"token does not open it": {token: "t", realm: "set below"},
	}
	for name, g := range failures {
		t.Run(name, func(t *testing.T) {
			if name == "token does not open it" {
				other := &bomRegistry{token: "other"}
				g.realm = other.serve(t).URL + "/token"
			}
			srv := g.serve(t)
			ok, err := p.present(ctx, "http", host(srv), pinBOM, "2.3.0")
			if ok || err == nil {
				t.Fatalf("present: %v %v, want an error", ok, err)
			}
		})
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	if ok, err := p.present(ctx, "http", host(closed), pinBOM, "2.3.0"); ok || err == nil {
		t.Fatalf("unreachable registry: %v %v, want an error", ok, err)
	}
}

// probeBOM reads as a region's own Harbor answers after the cutover: over TLS
// with a certificate of the chain cutover-harbor-ca, from a private project
// that opens only to the region's robot.
func TestProbeBOM(t *testing.T) {
	t.Parallel()
	g := &bomRegistry{held: []string{"2.3.0"}, token: "robot-pull", login: "robot:pw", tls: true}
	srv := g.serve(t)
	host := strings.TrimPrefix(srv.URL, "https://")
	read := func(login registryLogin) (bool, error) {
		return probeBOM(context.Background(), "https", host, pinBOM, "2.3.0", login)
	}
	if ok, err := read(registryLogin{user: "robot", password: "pw", chain: pinChain()}); !ok || err != nil || len(g.asked) != 1 {
		t.Fatalf("probeBOM: %v %v, %d token requests; want true through the registry's token", ok, err, len(g.asked))
	}
	if ok, err := read(registryLogin{user: "robot", password: "pw"}); ok || err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("probeBOM without the chain: %v %v, want a certificate error", ok, err)
	}
	for _, login := range []registryLogin{{chain: pinChain()}, {user: "robot", password: "other", chain: pinChain()}} {
		if ok, err := read(login); ok || err == nil || !strings.Contains(err.Error(), "HTTP 401") {
			t.Fatalf("probeBOM with user %q: %v %v, want an error of HTTP 401", login.user, ok, err)
		}
	}

	cert := srv.Certificate()
	failing := func() (*x509.CertPool, error) { return nil, errors.New("no system roots") }
	if _, err := cert.Verify(x509.VerifyOptions{Roots: rootsWith(pinChain(), failing)}); err != nil {
		t.Fatalf("the chain alone does not verify the registry: %v", err)
	}
	if roots := rootsWith(nil, failing); !roots.Equal(x509.NewCertPool()) {
		t.Fatal("no chain and no system roots trust a certificate")
	}
	system := x509.NewCertPool()
	system.AddCert(cert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: rootsWith(nil, func() (*x509.CertPool, error) { return system, nil })}); err != nil {
		t.Fatalf("the system roots are not kept: %v", err)
	}
}

// otherAuthority is a certificate authority that vouches for no httptest server.
func otherAuthority(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other"}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// kubeconfigClients builds a client that reads only from a server the
// kubeconfig's own certificate authority vouches for.
func TestKubeconfigClients(t *testing.T) {
	t.Parallel()
	if _, err := kubeconfigClients([]byte("kind: Config\n")); err == nil {
		t.Fatal("a kubeconfig without a cluster builds a client")
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"major":"1","minor":"31","gitVersion":"v1.31.0"}`)
	}))
	defer srv.Close()
	kubeconfig := func(authority []byte) []byte {
		ca := ""
		if authority != nil {
			ca = "\n    certificate-authority-data: " + base64.StdEncoding.EncodeToString(authority)
		}
		return []byte("apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: " + srv.URL + ca + "\n" +
			"contexts:\n- name: x\n  context:\n    cluster: c\n    user: u\ncurrent-context: x\nusers:\n- name: u\n  user: {}\n")
	}
	if _, err := kubeconfigClients(kubeconfig(nil)); err == nil || !strings.Contains(err.Error(), "no certificate authority") {
		t.Fatalf("a kubeconfig without an authority: %v, want no client", err)
	}
	cs, err := kubeconfigClients(kubeconfig(pinChain()))
	if err != nil {
		t.Fatalf("kubeconfigClients: %v", err)
	}
	if v, err := cs.Discovery().ServerVersion(); err != nil || v.GitVersion != "v1.31.0" {
		t.Fatalf("the server its authority vouches for answers %v %v, want v1.31.0", v, err)
	}
	other, err := kubeconfigClients(kubeconfig(otherAuthority(t)))
	if err != nil {
		t.Fatalf("kubeconfigClients with another authority: %v", err)
	}
	if v, err := other.Discovery().ServerVersion(); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("a server another authority vouches for answers %v %v, want a certificate error", v, err)
	}
}

// NewReleaseRoute reads the registries with probeBOM and the follower
// clusters with kubeconfigClients.
func TestNewReleaseRouteWiresTheReads(t *testing.T) {
	t.Parallel()
	rt := NewReleaseRoute(nil)
	if reflect.ValueOf(rt.bomPresent).Pointer() != reflect.ValueOf(probeBOM).Pointer() {
		t.Fatal("bomPresent is not probeBOM")
	}
	if reflect.ValueOf(rt.followerClients).Pointer() != reflect.ValueOf(kubeconfigClients).Pointer() {
		t.Fatal("followerClients is not kubeconfigClients")
	}
	if reflect.ValueOf(rt.kitVerified).Pointer() != reflect.ValueOf(verifyKit).Pointer() {
		t.Fatal("kitVerified is not verifyKit")
	}
	if reflect.ValueOf(rt.fluxGet).Pointer() != reflect.ValueOf(fluxRead).Pointer() {
		t.Fatal("fluxGet is not fluxRead")
	}
}
