package provisioner

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// testKey is an ECDSA P-256 key pair, the kind cosign makes, and the PEM of its public half.
type testKey struct {
	priv *ecdsa.PrivateKey
	pub  []byte
}

func newTestKey(t *testing.T) testKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return testKey{k, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})}
}

func digestOf(b []byte) string { s := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(s[:]) }

// fakeRegistry serves the distribution API for the paths it holds; anything
// else is 404. With token set, every /v2/ read first answers 401 with a bearer
// challenge whose realm hands out that token.
type fakeRegistry struct {
	files map[string][]byte // "/v2/<repo>/manifests/<ref>" or "/v2/<repo>/blobs/<digest>"
	token string
	srv   *httptest.Server
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	f := &fakeRegistry{files: map[string][]byte{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if !strings.HasPrefix(r.URL.Query().Get("scope"), "repository:") {
				http.Error(w, "no scope", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"token":"` + f.token + `"}`))
			return
		}
		if f.token != "" && r.Header.Get("Authorization") != "Bearer "+f.token {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+f.srv.URL+`/token",service="fake"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		b, ok := f.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.Header().Set("Docker-Content-Digest", digestOf(b))
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// put stores the kit <repo>/catalyst-kit:<tag>; signer signs it (nil: no signature).
func (f *fakeRegistry) put(t *testing.T, repo, tag string, signer *testKey) {
	t.Helper()
	f.putKit(t, repo, tag, signer, digestOf([]byte(repo+tag)))
}

// putKit is put for a kit with the one layer that has the digest layer.
func (f *fakeRegistry) putKit(t *testing.T, repo, tag string, signer *testKey, layer string) {
	t.Helper()
	repo += "/catalyst-kit"
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[{"digest":"` + layer + `"}]}`)
	d := digestOf(manifest)
	f.files["/v2/"+repo+"/manifests/"+tag] = manifest
	if signer == nil {
		return
	}
	payload := []byte(`{"critical":{"identity":{"docker-reference":"` + repo + `"},"image":{"docker-manifest-digest":"` + d + `"},"type":"cosign container image signature"},"optional":null}`)
	sum := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, signer.priv, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	f.files["/v2/"+repo+"/blobs/"+digestOf(payload)] = payload
	f.files["/v2/"+repo+"/manifests/sha256-"+strings.TrimPrefix(d, "sha256:")+".sig"] = []byte(`{"schemaVersion":2,"layers":[{"mediaType":"application/vnd.dev.cosign.simplesigning.v1+json","digest":"` +
		digestOf(payload) + `","annotations":{"` + sigAnnotation + `":"` + base64.StdEncoding.EncodeToString(sig) + `"}}]}`)
}

const (
	testRelease   = "openova-io/release"
	testCands     = "openova-io/release-candidates"
	testVersion   = "2.2.0"
	testRunning   = "2.1.0"
	testCandidate = "20261120T060000Z-4be7a11"
)

// TestResolveReleaseEveryCombination is the table of the request field
// releaseVersion: every form of the field, on every kind of parent, against
// every state of the kit it names in the registry. Each cell is installed (with
// the version kept on the deployment and, for a candidate, the kit key
// CATALOG_URL) or refused with its code.
func TestResolveReleaseEveryCombination(t *testing.T) {
	release, other := newTestKey(t), newTestKey(t)
	type parent struct {
		running    string // the release the parent runs; "" none (installed from Git)
		candidates bool   // the parent reads the candidates repository
	}
	parents := map[string]parent{"runs a release": {testRunning, false}, "installed from Git": {"", false}, "the gate's parent": {"", true}}
	forms := map[string]string{"absent": "", "a release version": testVersion, "a candidate id": testCandidate, "neither form": "v2.2.0"}
	// The table: for each parent and form, the refusal that holds whatever the
	// registry holds, or "" when the cell is decided by the state of the kit.
	fixed := map[string]string{
		"runs a release/absent": "", "runs a release/a release version": "", "runs a release/a candidate id": "release-candidates-not-read", "runs a release/neither form": "invalid-field",
		"installed from Git/absent": "release-not-named", "installed from Git/a release version": "", "installed from Git/a candidate id": "release-candidates-not-read", "installed from Git/neither form": "invalid-field",
		"the gate's parent/absent": "release-not-named", "the gate's parent/a release version": "", "the gate's parent/a candidate id": "", "the gate's parent/neither form": "invalid-field",
	}
	states := map[string]string{"signed by the release key": "", "absent": "release-not-in-registry", "unsigned": "release-not-signed", "signed by another key": "release-signed-by-another-key"}
	cells := 0
	for pn, p := range parents {
		for fn, form := range forms {
			for sn, stateRefusal := range states {
				cells++
				t.Run(pn+"/"+fn+"/"+sn, func(t *testing.T) {
					reg := newFakeRegistry(t)
					// The kit the cell names: the request's version, else the parent's own.
					tag, repo := form, testRelease
					if form == "" {
						tag = p.running
					}
					if upstream.IsCandidateID(tag) {
						repo = testCands
					}
					switch sn {
					case "signed by the release key":
						reg.put(t, repo, tag, &release)
					case "unsigned":
						reg.put(t, repo, tag, nil)
					case "signed by another key":
						reg.put(t, repo, tag, &other)
					}
					src := &ReleaseSource{Scheme: "http", Host: strings.TrimPrefix(reg.srv.URL, "http://"), ReleasePath: testRelease, PublicKey: release.pub,
						Running: func(context.Context) (string, error) { return p.running, nil }, Client: reg.srv.Client()}
					if p.candidates {
						src.CandidatesPath = testCands
					}
					req := Request{ReleaseVersion: form}
					err := src.Resolve(context.Background(), &req)
					want := fixed[pn+"/"+fn]
					if want == "" {
						want = stateRefusal
					}
					var rr *ReleaseRefusal
					switch {
					case want == "" && err != nil:
						t.Fatalf("refused (%v), want installed", err)
					case want == "":
						wantCatalog := ""
						if repo == testCands {
							wantCatalog = src.Scheme + "://" + src.Host + "/" + testCands + "/catalyst-kit"
						}
						if req.ReleaseVersion != tag || req.KitKeys[CatalogKitKey] != wantCatalog {
							t.Fatalf("installed %q with %s %q, want %q and %q", req.ReleaseVersion, CatalogKitKey, req.KitKeys[CatalogKitKey], tag, wantCatalog)
						}
					case !errors.As(err, &rr) || rr.Code != want || rr.Field != "releaseVersion" || rr.Message == "":
						t.Fatalf("got %v, want the refusal %s with its sentence", err, want)
					case req.ReleaseVersion != form || req.KitKeys != nil:
						t.Fatalf("a refusal changed the request: %+v", req)
					}
				})
			}
		}
	}
	if cells != 48 {
		t.Fatalf("%d cells, want 3 parents x 4 forms x 4 states", cells)
	}
}

// The sentences of the refusals, one per code, as the create answers them.
func TestResolveReleaseSentences(t *testing.T) {
	release := newTestKey(t)
	reg := newFakeRegistry(t)
	reg.put(t, testCands, testCandidate, &release)
	src := &ReleaseSource{Scheme: "http", Host: strings.TrimPrefix(reg.srv.URL, "http://"), ReleasePath: testRelease, PublicKey: release.pub, Client: reg.srv.Client(),
		Running: func(context.Context) (string, error) { return "", nil }}
	for form, want := range map[string]string{
		"":            "this parent runs no release of its own (it was installed from Git): the request must name the release to install in releaseVersion",
		testCandidate: "releaseVersion " + testCandidate + " is a candidate of the release train, and this parent does not read the candidates repository",
		testVersion:   "the release 2.2.0 is not in the registry: " + src.Host + "/" + testRelease + "/catalyst-kit:2.2.0 does not exist",
	} {
		if err := src.Resolve(context.Background(), &Request{ReleaseVersion: form}); err == nil || err.Error() != want {
			t.Errorf("%q: got %v, want %q", form, err, want)
		}
	}
	// A parent whose own release cannot be read refuses; it never guesses one.
	src.Running = func(context.Context) (string, error) { return "", errors.New("forbidden") }
	var rr *ReleaseRefusal
	if err := src.Resolve(context.Background(), &Request{}); !errors.As(err, &rr) || rr.Status != http.StatusServiceUnavailable || rr.Code != "release-not-read" {
		t.Errorf("an unreadable running release: got %v", err)
	}
}

// Whether this parent runs a release is either read or not known, and not
// known is never answered as none: with no in-cluster client, no reader, a
// read of the ConfigMap that fails or times out, a ConfigMap that exists
// without a value (only the kit artifact writes it, so that parent was not
// installed from Git), or a value of neither form, a create that names no
// release is answered 503 release-not-read with the reason, never 400
// release-not-named ("it was installed from Git"). Only an absent ConfigMap is
// a parent that runs none.
func TestRunningReleaseNotKnownIsNotNone(t *testing.T) {
	running := func(cm ...runtime.Object) *kfake.Clientset { return kfake.NewSimpleClientset(cm...) }
	failingWith := func(e error) *kfake.Clientset {
		c := running()
		c.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, e })
		return c
	}
	failing := failingWith(errors.New("configmaps \"sovereign-release\" is forbidden"))
	// holding <data>: the ConfigMap flux-system/sovereign-release as the kit writes it, with that data.
	holding := func(data map[string]string) *kfake.Clientset {
		return running(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "sovereign-release", Namespace: "flux-system"}, Data: data})
	}
	release := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "sovereign-release", Namespace: "flux-system"}, Data: map[string]string{"RELEASE_RUNNING_VERSION": testRunning}}
	const noValue = "the release this parent runs cannot be read (the ConfigMap flux-system/sovereign-release holds no RELEASE_RUNNING_VERSION): name the release to install in releaseVersion"
	for name, tc := range map[string]struct {
		reader         func(context.Context) (string, error)
		status         int
		code, sentence string
	}{
		"no in-cluster client": {RunningRelease(nil), http.StatusServiceUnavailable, "release-not-read",
			"the release this parent runs cannot be read (this process has no client of its own cluster, so the ConfigMap flux-system/sovereign-release cannot be read): name the release to install in releaseVersion"},
		"no reader": {nil, http.StatusServiceUnavailable, "release-not-read",
			"the release this parent runs cannot be read (this process has no reader of it): name the release to install in releaseVersion"},
		"a read that fails": {RunningRelease(failing), http.StatusServiceUnavailable, "release-not-read",
			"the release this parent runs cannot be read (configmaps \"sovereign-release\" is forbidden): name the release to install in releaseVersion"},
		"a read that times out": {RunningRelease(failingWith(context.DeadlineExceeded)), http.StatusServiceUnavailable, "release-not-read",
			"the release this parent runs cannot be read (context deadline exceeded): name the release to install in releaseVersion"},
		"the ConfigMap with an empty value": {RunningRelease(holding(map[string]string{"RELEASE_RUNNING_VERSION": ""})), http.StatusServiceUnavailable, "release-not-read", noValue},
		"the ConfigMap with a blank value":  {RunningRelease(holding(map[string]string{"RELEASE_RUNNING_VERSION": " \t "})), http.StatusServiceUnavailable, "release-not-read", noValue},
		"the ConfigMap without the key":     {RunningRelease(holding(map[string]string{"GITOPS_REVISION": "abc"})), http.StatusServiceUnavailable, "release-not-read", noValue},
		"the ConfigMap without data":        {RunningRelease(holding(nil)), http.StatusServiceUnavailable, "release-not-read", noValue},
		"the ConfigMap with a value of no form": {RunningRelease(holding(map[string]string{"RELEASE_RUNNING_VERSION": "v2.1.0"})), http.StatusServiceUnavailable, "release-not-read",
			"the release this parent runs cannot be read (RELEASE_RUNNING_VERSION of the ConfigMap flux-system/sovereign-release is \"v2.1.0\", neither a release version nor a candidate id of the release train): name the release to install in releaseVersion"},
		"no ConfigMap sovereign-release": {RunningRelease(running()), http.StatusBadRequest, "release-not-named",
			"this parent runs no release of its own (it was installed from Git): the request must name the release to install in releaseVersion"},
	} {
		var rr *ReleaseRefusal
		err := (&ReleaseSource{ReleasePath: testRelease, Running: tc.reader}).Resolve(context.Background(), &Request{})
		if !errors.As(err, &rr) || rr.Status != tc.status || rr.Code != tc.code || rr.Message != tc.sentence {
			t.Errorf("%s: got %v, want %d %s: %s", name, err, tc.status, tc.code, tc.sentence)
		}
	}
	if v, err := RunningRelease(running(release))(context.Background()); err != nil || v != testRunning {
		t.Errorf("a parent that runs %s: got %q, %v", testRunning, v, err)
	}
	if v, err := RunningRelease(holding(map[string]string{"RELEASE_RUNNING_VERSION": " " + testRunning + "\n"}))(context.Background()); err != nil || v != testRunning {
		t.Errorf("a value with blanks around %s: got %q, %v", testRunning, v, err)
	}
}

// The description of RELEASE_VERSION in contract C5 says what first boot
// does with an empty value: the shared first-boot template reads the kit
// artifact at a tag no registry holds, so the description names that very
// tag, and no longer says that an empty value follows a channel. (The
// workflow of this package runs on a change of either file.)
func TestReleaseVersionEmptyIsDescribedAsFirstBootReadsIt(t *testing.T) {
	m := regexp.MustCompile(`variables\["RELEASE_VERSION"\] != "" \? variables\["RELEASE_VERSION"\] : "([^"]+)"`).FindAllStringSubmatch(readProviderFile(t, filepath.Join("_shared", "cloudinit-control-plane.tftpl")), -1)
	if len(m) != 1 {
		t.Fatalf("the first-boot template gives an empty RELEASE_VERSION a tag %d times, want once", len(m))
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(modulePath(t)))), "docs", "contracts", "c5-upstream-variables.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Properties map[string]struct {
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	d := doc.Properties["RELEASE_VERSION"].Description
	if want := "Empty: first boot reads the kit artifact at the tag " + m[0][1] + ", which no registry holds"; !strings.Contains(d, want) || strings.Contains(d, "channel tag") {
		t.Errorf("the description of RELEASE_VERSION is %q: want it to say %q and nothing of a channel tag", d, want)
	}
}

// A registry that asks for a bearer token gets one from the realm it names;
// a signature whose payload names another digest does not verify.
func TestResolveReleaseTokenAndDigest(t *testing.T) {
	release := newTestKey(t)
	reg := newFakeRegistry(t)
	reg.token = "anonymous-pull"
	reg.put(t, testRelease, testVersion, &release)
	src := &ReleaseSource{Scheme: "http", Host: strings.TrimPrefix(reg.srv.URL, "http://"), ReleasePath: testRelease, PublicKey: release.pub, Client: reg.srv.Client()}
	req := Request{ReleaseVersion: testVersion}
	if err := src.Resolve(context.Background(), &req); err != nil || req.ReleaseVersion != testVersion {
		t.Fatalf("behind a token: %v", err)
	}
	// The signature of 2.2.0 moved onto the kit of 2.3.0: its payload names the digest of 2.2.0.
	old := reg.files["/v2/"+testRelease+"/catalyst-kit/manifests/"+testVersion]
	reg.put(t, testRelease, "2.3.0", nil)
	sig := "/v2/" + testRelease + "/catalyst-kit/manifests/sha256-" + strings.TrimPrefix(digestOf(old), "sha256:") + ".sig"
	reg.files["/v2/"+testRelease+"/catalyst-kit/manifests/sha256-"+strings.TrimPrefix(digestOf(reg.files["/v2/"+testRelease+"/catalyst-kit/manifests/2.3.0"]), "sha256:")+".sig"] = reg.files[sig]
	var rr *ReleaseRefusal
	if err := src.Resolve(context.Background(), &Request{ReleaseVersion: "2.3.0"}); !errors.As(err, &rr) || rr.Code != "release-signed-by-another-key" {
		t.Fatalf("a signature of another digest: got %v", err)
	}
}

// A hold is admitted only for a release whose kit takes the hours; a create
// without a hold reads no layer.
func TestResolveReleaseKnowsTheHold(t *testing.T) {
	release := newTestKey(t)
	reg := newFakeRegistry(t)
	src := &ReleaseSource{Scheme: "http", Host: strings.TrimPrefix(reg.srv.URL, "http://"), ReleasePath: testRelease, PublicKey: release.pub, Client: reg.srv.Client()}
	pack := func(content string) []byte {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, _ = zw.Write([]byte(content))
		_ = zw.Close()
		return b.Bytes()
	}
	kit, err := os.ReadFile("../../../../../../clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml")
	if err != nil {
		t.Fatal(err)
	}
	this, older := pack(string(kit)), pack("cutover: ${FIRE_CUTOVER:=true}")
	for _, tc := range []struct {
		name          string
		named, served []byte // the layer the manifest names, and what the registry sends for it (nil: 404)
		hours         HoldHours
		code          string
	}{
		{name: "a hold and a kit that takes it", named: this, served: this, hours: 6},
		{name: "a hold and an older kit", named: older, served: older, hours: 6, code: "release-knows-no-hold"},
		{name: "no hold and an older kit", named: older},
		{name: "a hold and a layer that is not there", named: this, hours: 6, code: "release-not-verified"},
		{name: "a hold and a layer of another digest", named: older, served: this, hours: 6, code: "release-not-verified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob := "/v2/" + testRelease + "/catalyst-kit/blobs/" + digestOf(tc.named)
			reg.putKit(t, testRelease, testVersion, &release, digestOf(tc.named))
			delete(reg.files, blob)
			if tc.served != nil {
				reg.files[blob] = tc.served
			}
			err := src.Resolve(context.Background(), &Request{ReleaseVersion: testVersion, ReleaseAfterHours: tc.hours})
			if tc.code == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var rr *ReleaseRefusal
			if !errors.As(err, &rr) || rr.Code != tc.code {
				t.Fatalf("got %v, want %s", err, tc.code)
			}
			if tc.code == "release-knows-no-hold" && (rr.Status != http.StatusBadRequest || rr.Field != "releaseAfterHours") {
				t.Errorf("refused with %d for the field %s", rr.Status, rr.Field)
			}
		})
	}
}

// The rule of gitopsBranch, and AdmitRelease without a release source.
func TestAdmitReleaseGitopsBranch(t *testing.T) {
	before := Releases
	t.Cleanup(func() { Releases = before })
	Releases = nil
	t.Setenv("CATALYST_GITOPS_BRANCH", "")
	for _, tc := range []struct {
		branch, version string
		refused         bool
	}{
		{"", "", false}, {"main", "", false}, {"main", testVersion, false},
		{"rc/" + testCandidate, testCandidate, false},
		{"rc/" + testCandidate, "", true}, {"rc/" + testCandidate, "20261121T060000Z-1234567", true}, {"rc/" + testCandidate, testVersion, true},
		{"feature/x", "", true},
	} {
		err := AdmitRelease(context.Background(), &Request{GitopsBranch: tc.branch, ReleaseVersion: tc.version})
		var rr *ReleaseRefusal
		if tc.refused != (err != nil) || (tc.refused && (!errors.As(err, &rr) || rr.Field != "gitopsBranch" || !strings.Contains(rr.Message, "releaseVersion"))) {
			t.Errorf("gitopsBranch %q with releaseVersion %q: %v, refused want %v", tc.branch, tc.version, err, tc.refused)
		}
	}
	// With a release source the release is resolved too.
	Releases = &ReleaseSource{Running: func(context.Context) (string, error) { return "", nil }}
	if err := AdmitRelease(context.Background(), &Request{}); err == nil || !strings.Contains(err.Error(), "runs no release") {
		t.Errorf("AdmitRelease with a source: %v", err)
	}
}

// The child's variables document carries the resolved release and the
// committed release key; a candidate's CATALOG_URL passes as a kit key
// (TestChildVariablesKitAddress holds its value). A request can set neither the
// key nor CATALOG_URL: the first is a contract key and the second is no
// settable kit key.
func TestChildVariablesCarryTheReleaseAndTheKey(t *testing.T) {
	req := cpsRequest()
	req.ReleaseVersion = testCandidate
	req.KitKeys = map[string]string{CatalogKitKey: "https://ghcr.io/" + testCands + "/catalyst-kit"}
	doc, err := childVariables(req, "https://console.openova.io/sovereign")
	if err != nil {
		t.Fatal(err)
	}
	if doc["RELEASE_VERSION"] != testCandidate || doc["RELEASE_PUBLIC_KEY_B64"] != upstream.ReleasePublicKeyB64() || !strings.HasSuffix(doc[CatalogKitKey], "/"+testCands+"/catalyst-kit") {
		t.Errorf("RELEASE_VERSION %q, RELEASE_PUBLIC_KEY_B64 %q, CATALOG_URL %q", doc["RELEASE_VERSION"], doc["RELEASE_PUBLIC_KEY_B64"], doc[CatalogKitKey])
	}
	req.KitKeys = map[string]string{"RELEASE_PUBLIC_KEY_B64": "a2V5"}
	if _, err := childVariables(req, "https://console.openova.io/sovereign"); err == nil || !strings.Contains(err.Error(), "a key of contract C5") {
		t.Errorf("a request's RELEASE_PUBLIC_KEY_B64: %v", err)
	}
	for _, key := range []string{CatalogKitKey, "RELEASE_PUBLIC_KEY_B64"} {
		if err := refuseUnsettableKitKeys(map[string]string{key: "x"}, SettableKitKeys); err == nil {
			t.Errorf("a request's kitKeys %s is not refused", key)
		}
	}
	settable, err := os.ReadFile("../../cmd/api/contract/c5-kit-keys-settable.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(settable), "\n") {
		if k := strings.TrimSpace(line); k == CatalogKitKey || k == "RELEASE_PUBLIC_KEY_B64" {
			t.Errorf("%s is settable by a request (c5-kit-keys-settable.txt); only the parent sets it", k)
		}
	}
	var raw map[string]any
	if b, _ := json.Marshal(Request{}); json.Unmarshal(b, &raw) != nil || raw["releaseVersion"] != nil {
		t.Errorf("an empty releaseVersion is written: %s", b)
	}
}

// A child has no login at first boot, so a parent installed from Git hands it
// the kit of a candidate at the origin registry of its own provider, under the
// proxy project of the parent's registry. The request keeps the address the
// parent checked, for the next provider group. A parent with a registry of its
// own hands the address as it is, and a release version carries none.
func TestChildVariablesKitAddress(t *testing.T) {
	const (
		near   = "http://origin.nearcloud.example:5000"
		far    = "https://origin.farcloud.example"
		apiURL = "https://console.parent.example/sovereign"
	)
	for name, address := range map[string]string{"nearcloud": near, "farcloud": far} {
		OriginRegistryByProvider[name] = address
		t.Cleanup(func() { delete(OriginRegistryByProvider, name) })
	}
	_, legacy, err := legacyOwnVariables(apiURL)
	if err != nil {
		t.Fatal(err)
	}
	upstreamKit := "https://" + legacy.LocalRegistryHost + "/" + testCands + "/catalyst-kit"
	ownKit := "https://" + ownRegistry + "/" + testCands + "/catalyst-kit"
	kitKeys := func(url string) map[string]string { return map[string]string{CatalogKitKey: url} }
	own := &OwnDocResult{Own: ownDocument(t, "mothership"), Found: true}
	for _, tc := range []struct {
		name, provider, version string
		kitKeys                 map[string]string
		own                     *OwnDocResult
		want                    string
	}{
		{"an origin over plain http", "nearcloud", testCandidate, kitKeys(upstreamKit), nil, near + "/proxy-ghcr/" + testCands + "/catalyst-kit"},
		{"an origin over https", "farcloud", testCandidate, kitKeys(upstreamKit), nil, far + "/proxy-ghcr/" + testCands + "/catalyst-kit"},
		{"a provider without an address of its own", "plaincloud", testCandidate, kitKeys(upstreamKit), nil, legacyOriginRegistry + "/proxy-ghcr/" + testCands + "/catalyst-kit"},
		{"a registry the parent proxies nothing of", "nearcloud", testCandidate, kitKeys(ownKit), nil, ownKit},
		{"a parent whose own registry serves the kit", "nearcloud", testCandidate, kitKeys(ownKit), own, ownKit},
		{"a release version", "nearcloud", testVersion, nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := cpsRequest()
			req.Provider, req.ReleaseVersion, req.KitKeys, req.OwnDoc = tc.provider, tc.version, tc.kitKeys, tc.own
			if req.OwnDoc == nil {
				req.OwnDoc = &OwnDocResult{}
			}
			before := req.KitKeys[CatalogKitKey]
			doc, err := childVariables(req, apiURL)
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := doc[CatalogKitKey]; got != tc.want || ok != (tc.want != "") {
				t.Errorf("CATALOG_URL %q (set: %v), want %q", got, ok, tc.want)
			}
			if req.KitKeys[CatalogKitKey] != before {
				t.Errorf("the request now holds %q, want the address the parent checked, %q", req.KitKeys[CatalogKitKey], before)
			}
		})
	}
}

// NewReleaseSource reads what its children read: the parent's registry and
// release repository, and the committed release key; it signs in with the pull
// token of the parent, and has no login without one.
func TestNewReleaseSourceIsWhatChildrenRead(t *testing.T) {
	if s := NewReleaseSource("", " \n", nil); s.User != "" || s.Password != "" {
		t.Errorf("a blank pull token gives the login %q, want none", s.User)
	}
	s := NewReleaseSource(" openova-io/release-candidates/ ", " fixture-pull-token\n", nil)
	if s.User != "openova-bot" || s.Password != "fixture-pull-token" {
		t.Errorf("the pull token gives the user %q and the password %q", s.User, s.Password)
	}
	_, own, _ := legacyOwnVariables("https://console.openova.io/sovereign")
	key, _ := base64.StdEncoding.DecodeString(upstream.ReleasePublicKeyB64())
	if s.Scheme != "https" || s.Host != own.LocalRegistryHost || s.ReleasePath != own.PathRelease || s.CandidatesPath != testCands || string(s.PublicKey) != string(key) {
		t.Errorf("source %+v", s)
	}
	if _, err := releaseKey(s.PublicKey); err != nil {
		t.Errorf("the committed release key does not parse: %v", err)
	}
}

// releaseAnswer: a refusal of the request is a field error of its field with its
// code first; a registry that cannot be read keeps its status.
func TestReleaseAnswer(t *testing.T) {
	status, err := releaseAnswer(&ReleaseRefusal{Status: http.StatusBadRequest, Code: "release-not-signed", Field: "releaseVersion", Message: "m"})
	var fe *providers.FieldError
	if status != http.StatusBadRequest || !errors.As(err, &fe) || fe.Field != "releaseVersion" || fe.Message != "release-not-signed: m" {
		t.Errorf("a refusal: %d %v", status, err)
	}
	if status, err = releaseAnswer(&ReleaseRefusal{Status: http.StatusBadGateway, Code: "release-not-verified", Message: "m"}); status != http.StatusBadGateway || err.Error() != "release-not-verified: m" || errors.As(err, &fe) {
		t.Errorf("an unreadable registry: %d %v", status, err)
	}
}
