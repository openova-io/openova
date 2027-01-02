package lifecycle

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	gitfake "github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// The move of a release (FND-142): the one commit of PUT /api/v1/sovereign/release
// writes every region's document and catalogue; Flux applies it.

// fluxStatus is what a region's cluster reports of its catalogue and its kit.
type fluxStatus struct {
	catReady, catReason, catRev, kitReady, kitRev string
	err                                           error
}

// appliedAt is a region whose catalogue and kit are Ready at the release v.
func appliedAt(v string) fluxStatus {
	return fluxStatus{"True", "Succeeded", v + "@sha256:aa", "True", v + "@sha256:aa", nil}
}

// moveRegion is a region before the request: its catalogue's tag and the
// release it names as the one before, its document's RELEASE_VERSION, the
// release its cluster runs and what Flux reports.
type moveRegion struct {
	tag, version, previous, running string
	flux                            fluxStatus
	closed, noCatalog, noKey        bool
	catalog                         []byte
}

// kitCall is a check of a region's kit: the login is user:password.
type kitCall struct {
	scheme, host, repo, tag, login, key string
	chain                               bool
}

type moveFix struct {
	w       *gitfake.Writer
	rt      *ReleaseRoute
	kits    []kitCall
	kitErr  error
	regions map[string]moveRegion
}

// moveCatalog is a region's catalogue at tag, naming previous as the release
// that ran before.
func moveCatalog(url, tag, previous string) []byte {
	s := string(catSeed(tag, url))
	if previous != "" {
		s = strings.Replace(s, "    catalyst.openova.io/change-id: seed\n", "    catalyst.openova.io/change-id: seed\n    "+PreviousReleaseAnnotation+": "+previous+"\n", 1)
	}
	return []byte(s)
}

// newMove seeds the regions alpha and beta as given, each with its own
// registry; with candidates, both were installed from the candidates.
func newMove(t *testing.T, regions map[string]moveRegion, candidates bool) *moveFix {
	t.Helper()
	f := &moveFix{w: gitfake.New(), regions: regions}
	t.Cleanup(f.w.Close)
	release := "openova-io/release"
	if candidates {
		release = "openova-io/release-candidates"
	}
	for region, host := range pinHosts {
		m := regions[region]
		extra := ""
		if candidates {
			extra = "  CATALOG_URL: https://" + host + "/" + release + "/catalyst-kit\n"
		}
		doc := strings.Replace(string(pinDoc(region, "https", host, extra)), `RELEASE_VERSION: ""`, `RELEASE_VERSION: "`+m.version+`"`, 1)
		if m.noKey {
			doc = strings.Replace(doc, "  RELEASE_PUBLIC_KEY_B64: "+pinKeyB64+"\n", "", 1)
		}
		f.w.Put(FleetRepo, kkPath(region), []byte(doc))
		catalog := m.catalog
		if catalog == nil {
			catalog = moveCatalog("oci://"+host+"/"+release+"/catalyst-kit", m.tag, m.previous)
		}
		if !m.noCatalog {
			f.w.Put(FleetRepo, catPath(region), catalog)
		}
		f.w.Put(FleetRepo, winPath(region), winSeed(!m.closed))
	}
	beta := followerCluster([]runtime.Object{pullSecret("ghcr-pull", map[string]string{pinRegistryBeta: "robot-beta:pw-beta"}),
		chainSecret(pinChain()), running(regions["beta"].running)})
	own := pinCluster(running(regions["alpha"].running), pullSecret("ghcr-pull", map[string]string{pinRegistryAlpha: "robot-alpha:pw-alpha"}))
	var bom []bomCall
	f.rt = pinRoute(f.w, own, bothHold("2.1.0", "2.2.0", "2.3.0", "2.3.1"), &bom)
	f.rt.followerClients = followers(map[string]kubernetes.Interface{"beta": beta})
	f.rt.kitVerified = func(_ context.Context, scheme, host, repo, tag string, login registryLogin, key []byte) error {
		f.kits = append(f.kits, kitCall{scheme, host, repo, tag, login.user + ":" + login.password, string(key), len(login.chain) > 0})
		return f.kitErr
	}
	f.rt.fluxGet = func(_ context.Context, cs kubernetes.Interface, p string) ([]byte, error) {
		s := f.regions["alpha"].flux
		if cs == kubernetes.Interface(beta) {
			s = f.regions["beta"].flux
		}
		if s.err != nil {
			return nil, s.err
		}
		switch p {
		case catalogAPIPath:
			return json.Marshal(map[string]any{"status": map[string]any{
				"conditions": []any{map[string]any{"type": "Ready", "status": s.catReady, "reason": s.catReason, "message": "m"}},
				"artifact":   map[string]any{"revision": s.catRev}}})
		case kitAPIPath:
			return json.Marshal(map[string]any{"status": map[string]any{
				"conditions":          []any{map[string]any{"type": "Ready", "status": s.kitReady, "reason": "r", "message": "m"}},
				"lastAppliedRevision": s.kitRev}})
		}
		return nil, errors.New("no object at " + p)
	}
	return f
}

// settled is a Sovereign whose regions run v, moved there from previous.
func settled(v, previous string) map[string]moveRegion {
	r := moveRegion{tag: v, version: v, previous: previous, running: v, flux: appliedAt(v)}
	return map[string]moveRegion{"alpha": r, "beta": r}
}

// catRead reads a region's catalogue back.
func catRead(t *testing.T, w *gitfake.Writer, region string) (map[string]any, string) {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, catPath(region))
	if err != nil {
		t.Fatalf("read the catalogue of %s: %v", region, err)
	}
	obj, tag, err := readCatalog(b)
	if err != nil {
		t.Fatalf("the catalogue of %s: %v", region, err)
	}
	return obj, tag
}

func field(obj map[string]any, keys ...string) any {
	var v any = obj
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

// snapshot is every file of both regions, to see that a refusal wrote none.
func snapshot(t *testing.T, w *gitfake.Writer) []string {
	t.Helper()
	var out []string
	for _, region := range []string{"alpha", "beta"} {
		for _, p := range []string{kkPath(region), catPath(region), winPath(region)} {
			b, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, p)
			out = append(out, p+"="+string(b)+"/"+errString(err))
		}
	}
	return out
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestReleaseMoveCommitsCatalogueAndDocumentTogether(t *testing.T) {
	t.Parallel()
	f := newMove(t, settled("2.2.0", "2.1.0"), false)
	rec := put(t, f.rt, admin, `{"version":"2.3.0"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	commits := f.w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits, want one for every region's document and catalogue", len(commits))
	}
	want := slices.Sorted(slices.Values([]string{catPath("alpha"), catPath("beta"), kkPath("alpha"), kkPath("beta")}))
	if got := slices.Sorted(slices.Values(commits[0].Paths)); !reflect.DeepEqual(got, want) {
		t.Fatalf("paths %v, want %v", got, want)
	}
	for region, host := range pinHosts {
		data, cid := kkData(t, f.w, region)
		if data["RELEASE_VERSION"] != "2.3.0" {
			t.Errorf("%s: RELEASE_VERSION %q", region, data["RELEASE_VERSION"])
		}
		obj, tag := catRead(t, f.w, region)
		checks := map[string][2]any{
			"tag":       {tag, "2.3.0"},
			"url":       {field(obj, "spec", "url"), "oci://" + host + "/openova-io/release/catalyst-kit"},
			"insecure":  {field(obj, "spec", "insecure"), nil},
			"interval":  {field(obj, "spec", "interval"), "10m"},
			"verify":    {field(obj, "spec", "verify"), map[string]any{"provider": "cosign", "secretRef": map[string]any{"name": "release-signing-key"}}},
			"previous":  {field(obj, "metadata", "annotations", PreviousReleaseAnnotation), "2.2.0"},
			"change-id": {field(obj, "metadata", "annotations", "catalyst.openova.io/change-id"), cid},
			"label":     {field(obj, "metadata", "labels", "app.kubernetes.io/managed-by"), "flux"},
		}
		for name, c := range checks {
			if !reflect.DeepEqual(c[0], c[1]) {
				t.Errorf("%s: %s is %v, want %v", region, name, c[0], c[1])
			}
		}
	}
	slices.SortFunc(f.kits, func(a, b kitCall) int { return strings.Compare(a.host, b.host) })
	wantKits := []kitCall{
		{"https", pinRegistryAlpha, "openova-io/release/catalyst-kit", "2.3.0", "robot-alpha:pw-alpha", pinReleasePEM, false},
		{"https", pinRegistryBeta, "openova-io/release/catalyst-kit", "2.3.0", "robot-beta:pw-beta", pinReleasePEM, true},
	}
	if !reflect.DeepEqual(f.kits, wantKits) {
		t.Fatalf("kit checks %+v, want %+v", f.kits, wantKits)
	}
}

// catMovingWriter changes region alpha's catalogue between the route's read
// and its commit.
type catMovingWriter struct{ *gitfake.Writer }

func (m catMovingWriter) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	m.Put(FleetRepo, catPath("alpha"), moveCatalog("oci://elsewhere.example.test/openova-io/release/catalyst-kit", "2.2.0", ""))
	return m.Writer.Commit(ctx, c)
}

func TestReleaseMoveCatalogueHeadMoved(t *testing.T) {
	t.Parallel()
	f := newMove(t, settled("2.2.0", "2.1.0"), false)
	f.rt.Git = catMovingWriter{f.w}
	rec := put(t, f.rt, admin, `{"version":"2.3.0"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"head-moved"`) {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if n := len(f.w.Commits()); n != 0 {
		t.Fatalf("%d commits over a catalogue that moved", n)
	}
}

// answered is the commit a request was answered with.
func answered(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var out struct {
		Commit string `json:"commit"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Commit == "" {
		t.Fatalf("answer %s names no commit: %v", rec.Body, err)
	}
	return out.Commit
}

// An identical second request writes nothing and answers with the commit
// that made the move, even when another commit sits on top of it.
func TestReleaseMoveSameRequestTwice(t *testing.T) {
	t.Parallel()
	f := newMove(t, settled("2.2.0", "2.1.0"), false)
	first := answered(t, put(t, f.rt, admin, `{"version":"2.3.0"}`))
	commits := f.w.Commits()
	if len(commits) != 1 || commits[0].SHA != first {
		t.Fatalf("commits %+v, want the one the answer names, %s", commits, first)
	}
	other := "clusters/" + kkFQDN + "/regions/alpha/other.yaml"
	f.w.Put(FleetRepo, other, []byte("another writer\n"))
	head, err := f.w.LastCommit(context.Background(), gitwrite.Catalog(), FleetRepo, other)
	if err != nil || head == first {
		t.Fatalf("the unrelated commit %q (%v) is not on top of %s", head, err, first)
	}
	if again := answered(t, put(t, f.rt, admin, `{"version":"2.3.0"}`)); again != first {
		t.Fatalf("the identical request answered %s, want the move's commit %s (the branch head is %s)", again, first, head)
	}
	if n := len(f.w.Commits()); n != 1 {
		t.Fatalf("%d commits, want the first request's only", n)
	}
}

// The commit of an identical request cannot be read: the request is refused,
// not answered with another commit.
func TestReleaseMoveSameRequestUnread(t *testing.T) {
	t.Parallel()
	f := newMove(t, settled("2.2.0", "2.1.0"), false)
	answered(t, put(t, f.rt, admin, `{"version":"2.3.0"}`))
	f.rt.Git = noLastCommit{f.w}
	rec := put(t, f.rt, admin, `{"version":"2.3.0"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"git-unavailable"`) {
		t.Fatalf("status %d: %s, want 503 git-unavailable", rec.Code, rec.Body)
	}
}

// noLastCommit is the fleet repository whose history cannot be read.
type noLastCommit struct{ *gitfake.Writer }

func (noLastCommit) LastCommit(context.Context, gitwrite.Scope, gitwrite.Repo, string) (string, error) {
	return "", gitwrite.ErrUnavailable
}

// A region whose move failed does not hold the release: the same release
// is moved again, a newer one repairs it, whichever of its catalogue or its
// kit failed (the architect's decision of 18 December).
func TestReleaseMoveAfterAFailure(t *testing.T) {
	t.Parallel()
	moved := moveRegion{tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.3.0", flux: appliedAt("2.3.0")}
	catFailed := moveRegion{tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.2.0",
		flux: fluxStatus{"False", "VerificationError", "2.2.0@sha256:aa", "True", "2.2.0@sha256:aa", nil}}
	kitFailed := moveRegion{tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.2.0",
		flux: fluxStatus{"True", "Succeeded", "2.3.0@sha256:aa", "False", "2.2.0@sha256:aa", nil}}
	runsFailed := moveRegion{tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.3.0",
		flux: fluxStatus{"True", "Succeeded", "2.3.0@sha256:aa", "False", "2.3.0@sha256:aa", nil}}
	cases := []struct {
		name    string
		beta    moveRegion
		version string
		// want is each region's tag and previous release after the commit;
		// a region absent from paths is not written.
		want  map[string][2]string
		paths []string
	}{
		{"the failed release again", catFailed, "2.3.0",
			map[string][2]string{"alpha": {"2.3.0", "2.2.0"}, "beta": {"2.3.0", "2.2.0"}}, []string{catPath("beta")}},
		{"a newer release over a failed catalogue", catFailed, "2.3.1",
			map[string][2]string{"alpha": {"2.3.1", "2.3.0"}, "beta": {"2.3.1", "2.2.0"}}, []string{catPath("alpha"), catPath("beta"), kkPath("alpha"), kkPath("beta")}},
		{"a newer release over a failed kit", kitFailed, "2.3.1",
			map[string][2]string{"alpha": {"2.3.1", "2.3.0"}, "beta": {"2.3.1", "2.2.0"}}, []string{catPath("alpha"), catPath("beta"), kkPath("alpha"), kkPath("beta")}},
		// The kit failed after the region came to run the tag: the release
		// before the newer one is the tag, not the one before it.
		{"a newer release over a failed kit that runs the tag", runsFailed, "2.3.1",
			map[string][2]string{"alpha": {"2.3.1", "2.3.0"}, "beta": {"2.3.1", "2.3.0"}}, []string{catPath("alpha"), catPath("beta"), kkPath("alpha"), kkPath("beta")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newMove(t, map[string]moveRegion{"alpha": moved, "beta": tc.beta}, false)
			oldBeta, _ := catRead(t, f.w, "beta")
			answer := answered(t, put(t, f.rt, admin, `{"version":"`+tc.version+`"}`))
			commits := f.w.Commits()
			if len(commits) != 1 || commits[0].SHA != answer {
				t.Fatalf("commits %+v, want one, the answer %s", commits, answer)
			}
			if got, want := slices.Sorted(slices.Values(commits[0].Paths)), slices.Sorted(slices.Values(tc.paths)); !reflect.DeepEqual(got, want) {
				t.Fatalf("paths %v, want %v", got, want)
			}
			for region, w := range tc.want {
				obj, tag := catRead(t, f.w, region)
				if tag != w[0] || field(obj, "metadata", "annotations", PreviousReleaseAnnotation) != w[1] {
					t.Errorf("%s: tag %q previous %v, want %q and %q", region, tag, field(obj, "metadata", "annotations", PreviousReleaseAnnotation), w[0], w[1])
				}
			}
			newBeta, _ := catRead(t, f.w, "beta")
			if field(newBeta, "metadata", "annotations", "catalyst.openova.io/change-id") == field(oldBeta, "metadata", "annotations", "catalyst.openova.io/change-id") {
				t.Errorf("the change id of the failed region stayed %v: Flux would not read its catalogue again", field(oldBeta, "metadata", "annotations", "catalyst.openova.io/change-id"))
			}
		})
	}
}

func TestReleaseMoveRefusals(t *testing.T) {
	t.Parallel()
	failed := moveRegion{tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.2.0",
		flux: fluxStatus{"False", "VerificationError", "2.2.0@sha256:aa", "True", "2.2.0@sha256:aa", nil}}
	moved := moveRegion{tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.3.0", flux: appliedAt("2.3.0")}
	stillMoving := moveRegion{tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.2.0",
		flux: fluxStatus{"True", "Succeeded", "2.3.0@sha256:aa", "True", "2.2.0@sha256:aa", nil}}
	with := func(base map[string]moveRegion, region string, change func(*moveRegion)) map[string]moveRegion {
		out := map[string]moveRegion{}
		for k, v := range base {
			out[k] = v
		}
		r := out[region]
		change(&r)
		out[region] = r
		return out
	}
	base := settled("2.2.0", "2.1.0")
	cases := []struct {
		name    string
		regions map[string]moveRegion
		body    string
		ended   bool
		kitErr  error
		status  int
		code    string
	}{
		{"no window open in a region", with(base, "beta", func(r *moveRegion) { r.closed = true }), `{"version":"2.3.0"}`, false, nil, 409, "window-closed"},
		{"the window ended", base, `{"version":"2.3.0"}`, true, nil, 409, "window-closed"},
		{"the kit is behind the catalogue", with(base, "beta", func(r *moveRegion) { r.flux.kitRev = "2.1.0@sha256:aa" }), `{"version":"2.3.0"}`, false, nil, 409, "release-moving"},
		{"the catalogue's tag is not the document's", with(base, "beta", func(r *moveRegion) { r.tag = "2.1.0" }), `{"version":"2.3.0"}`, false, nil, 409, "release-moving"},
		{"the cluster runs another release", with(base, "beta", func(r *moveRegion) { r.running = "2.1.0" }), `{"version":"2.3.0"}`, false, nil, 409, "release-moving"},
		{"a newer release beside a region still moving and one failed", map[string]moveRegion{"alpha": stillMoving, "beta": failed}, `{"version":"2.3.1"}`, false, nil, 409, "release-moving"},
		{"the failed release beside a region still moving", map[string]moveRegion{"alpha": stillMoving, "beta": failed}, `{"version":"2.3.0"}`, false, nil, 409, "release-moving"},
		{"an older release while a move is in flight", map[string]moveRegion{"alpha": moved, "beta": stillMoving}, `{"version":"2.2.0"}`, false, nil, 409, "release-moving"},
		{"an older release once the move applied", settled("2.3.0", "2.2.0"), `{"version":"2.2.0"}`, false, nil, 409, "release-older"},
		{"a document names another release than its catalogue", with(base, "beta", func(r *moveRegion) { r.version = "2.1.0" }), `{"version":"2.3.0"}`, false, nil, 409, "release-moving"},
		{"the catalogue's release while a document names another", with(base, "beta", func(r *moveRegion) { r.version = "2.1.0" }), `{"version":"2.2.0"}`, false, nil, 409, "release-moving"},
		{"the kit is signed by another key", base, `{"version":"2.3.0"}`, false, &provisioner.ReleaseRefusal{Status: 400, Code: "release-signed-by-another-key", Message: "m"}, 409, "release-not-signed"},
		{"the kit carries no signature", base, `{"version":"2.3.0"}`, false, &provisioner.ReleaseRefusal{Status: 400, Code: "release-not-signed", Message: "m"}, 409, "release-not-signed"},
		{"the kit is not in a region's registry", base, `{"version":"2.3.0"}`, false, &provisioner.ReleaseRefusal{Status: 400, Code: "release-not-in-registry", Message: "m"}, 409, "release-not-copied"},
		{"the kit cannot be read", base, `{"version":"2.3.0"}`, false, errors.New("dial tcp: i/o timeout"), 502, "release-not-verified"},
		{"a region's catalogue is not seeded", with(base, "beta", func(r *moveRegion) { r.noCatalog = true }), `{"version":"2.3.0"}`, false, nil, 409, "catalog-not-seeded"},
		{"a region's catalogue is not one", with(base, "beta", func(r *moveRegion) { r.catalog = []byte("kind: OCIRepository\nspec: [\n") }), `{"version":"2.3.0"}`, false, nil, 409, "bad-document"},
		{"a document holds no release key", with(base, "beta", func(r *moveRegion) { r.noKey = true }), `{"version":"2.3.0"}`, false, nil, 409, "bad-document"},
		{"a region's Flux cannot be read", with(base, "beta", func(r *moveRegion) { r.flux.err = errors.New("the server is gone") }), `{"version":"2.3.0"}`, false, nil, 502, "release-state-unread"},
		{"a candidate on a release install", settled("1.20261101.0", ""), `{"version":"` + testCandidate + `"}`, false, nil, 400, "bad-version"},
		{"a rollback names no version", map[string]moveRegion{"alpha": moved, "beta": failed}, `{"rollback":true}`, false, nil, 400, "bad-body"},
		{"a rollback to another release than the one before", map[string]moveRegion{"alpha": moved, "beta": failed}, `{"version":"2.1.0","rollback":true}`, false, nil, 409, "rollback-refused"},
		{"a rollback after the move converged", settled("2.3.0", "2.2.0"), `{"version":"2.2.0","rollback":true}`, false, nil, 409, "rollback-refused"},
		{"a rollback outside the window", map[string]moveRegion{"alpha": moved, "beta": failed}, `{"version":"2.2.0","rollback":true}`, true, nil, 409, "window-closed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMove(t, tc.regions, false)
			f.kitErr = tc.kitErr
			if tc.ended {
				f.rt.now = func() time.Time { return winNow.Add(3 * time.Hour) }
			}
			before := snapshot(t, f.w)
			rec := put(t, f.rt, admin, tc.body)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"`+tc.code+`"`) {
				t.Fatalf("status %d, want %d %s: %s", rec.Code, tc.status, tc.code, rec.Body)
			}
			if n := len(f.w.Commits()); n != 0 {
				t.Fatalf("%d commits on a refusal", n)
			}
			if after := snapshot(t, f.w); !reflect.DeepEqual(after, before) {
				t.Fatalf("a refusal changed the repository")
			}
		})
	}
}

func TestReleaseMoveRollback(t *testing.T) {
	t.Parallel()
	f := newMove(t, map[string]moveRegion{
		"alpha": {tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.3.0", flux: appliedAt("2.3.0")},
		"beta": {tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.2.0",
			flux: fluxStatus{"False", "VerificationError", "2.2.0@sha256:aa", "True", "2.2.0@sha256:aa", nil}},
	}, false)
	rec := put(t, f.rt, admin, `{"version":"2.2.0","rollback":true}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	commits := f.w.Commits()
	if len(commits) != 1 || len(commits[0].Paths) != 4 {
		t.Fatalf("commits %+v, want one of both regions' document and catalogue", commits)
	}
	for region := range pinHosts {
		obj, tag := catRead(t, f.w, region)
		data, _ := kkData(t, f.w, region)
		if tag != "2.2.0" || data["RELEASE_VERSION"] != "2.2.0" || field(obj, "metadata", "annotations", PreviousReleaseAnnotation) != nil {
			t.Errorf("%s: tag %q, RELEASE_VERSION %q, previous %v", region, tag, data["RELEASE_VERSION"], field(obj, "metadata", "annotations", PreviousReleaseAnnotation))
		}
	}
}

func TestReleaseMoveCandidate(t *testing.T) {
	t.Parallel()
	const from = "20261115T080000Z-1234567"
	r := moveRegion{tag: from, version: from, running: releaseOf(from), flux: appliedAt(from)}
	f := newMove(t, map[string]moveRegion{"alpha": r, "beta": r}, true)
	f.rt.bomPresent = func(_ context.Context, _, _, repo, tag string, _ registryLogin) (bool, error) {
		return repo == "openova-io/release-candidates/catalyst-bom" && tag == testCandidate, nil
	}
	rec := put(t, f.rt, admin, `{"version":"`+testCandidate+`"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	for region, host := range pinHosts {
		obj, tag := catRead(t, f.w, region)
		if tag != testCandidate || field(obj, "spec", "url") != "oci://"+host+"/openova-io/release-candidates/catalyst-kit" ||
			field(obj, "metadata", "annotations", PreviousReleaseAnnotation) != from {
			t.Errorf("%s: %v", region, obj)
		}
	}
	for _, k := range f.kits {
		if k.repo != "openova-io/release-candidates/catalyst-kit" || k.tag != testCandidate {
			t.Errorf("kit check %+v, want the candidate in the candidates", k)
		}
	}
}

// Two regions of two providers read their kit at two origin registries, whose
// names are in no pull Secret: the clusters hold the login of REGISTRY_HOST
// alone. Each origin is read without a login, as first boot reads it, and the
// moved catalogue keeps its address.
func TestReleaseMoveCandidateAtTheOrigins(t *testing.T) {
	t.Parallel()
	const (
		from  = "20261115T080000Z-1234567"
		login = "ghcr.io"
		repo  = "proxy-ghcr/openova-io/release-candidates/"
	)
	r := moveRegion{tag: from, version: from, running: releaseOf(from), flux: appliedAt(from)}
	f := newMove(t, map[string]moveRegion{"alpha": r, "beta": r}, true)
	origins := map[string][2]string{"alpha": {"http", "10.0.0.9:5000"}, "beta": {"https", "origin.example.test"}}
	for region, o := range origins {
		doc := string(pinDoc(region, "https", login, "  CATALOG_URL: "+o[0]+"://"+o[1]+"/"+repo+"catalyst-kit\n"))
		f.w.Put(FleetRepo, kkPath(region), []byte(strings.Replace(doc, `RELEASE_VERSION: ""`, `RELEASE_VERSION: "`+from+`"`, 1)))
		f.w.Put(FleetRepo, catPath(region), moveCatalog("oci://"+o[1]+"/"+repo+"catalyst-kit", from, ""))
	}
	beta := followerCluster([]runtime.Object{pullSecret("ghcr-pull", map[string]string{login: "robot:pw"}), running(releaseOf(from))})
	f.rt.followerClients = followers(map[string]kubernetes.Interface{"beta": beta})
	boms := map[string]string{}
	f.rt.bomPresent = func(_ context.Context, scheme, host, bom, tag string, l registryLogin) (bool, error) {
		boms[scheme+"://"+host] = l.user + ":" + l.password
		return bom == repo+"catalyst-bom" && tag == testCandidate, nil
	}
	rec := put(t, f.rt, admin, `{"version":"`+testCandidate+`"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if want := map[string]string{"http://10.0.0.9:5000": ":", "https://origin.example.test": ":"}; !reflect.DeepEqual(boms, want) {
		t.Errorf("registries read %v, want each origin without a login, %v", boms, want)
	}
	for region, o := range origins {
		obj, tag := catRead(t, f.w, region)
		var insecure any
		if o[0] == "http" {
			insecure = true
		}
		if tag != testCandidate || field(obj, "spec", "url") != "oci://"+o[1]+"/"+repo+"catalyst-kit" || field(obj, "spec", "insecure") != insecure {
			t.Errorf("%s: %v", region, obj)
		}
	}
	if len(f.kits) != 2 {
		t.Errorf("kit checks %+v, want one at each origin", f.kits)
	}
}

// A candidate older than the release the Sovereign runs is refused: what is
// ordered is the release the candidate's kit carries, not its id.
func TestReleaseMoveOlderCandidate(t *testing.T) {
	t.Parallel()
	const from = "20261115T080000Z-1234567"
	r := moveRegion{tag: from, version: from, running: releaseOf(from), flux: appliedAt(from)}
	f := newMove(t, map[string]moveRegion{"alpha": r, "beta": r}, true)
	rec := put(t, f.rt, admin, `{"version":"20261101T000000Z-1234567"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"release-older"`) {
		t.Fatalf("status %d, want 409 release-older: %s", rec.Code, rec.Body)
	}
	if n := len(f.w.Commits()); n != 0 {
		t.Fatalf("%d commits on a refusal", n)
	}
}

// releaseOf gives a candidate the version versionOf of release-publish
// (tools/guards/cmd/release-publish) gives it: the time without its leading
// zeros, 0 for midnight; a release is its own.
func TestReleaseOfCandidate(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"20261218T091712Z-0a1b2c3": "1.20261218.91712",
		"20261218T000000Z-0a1b2c3": "1.20261218.0",
		"20261218T235959Z-0a1b2c3": "1.20261218.235959",
		"2.3.0":                    "2.3.0",
	} {
		if got := releaseOf(in); got != want {
			t.Errorf("releaseOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// The moved catalogue is insecure only when its kit is read over http,
// whatever it held before.
func TestReleaseCatalogInsecureOnlyOverHTTP(t *testing.T) {
	t.Parallel()
	cases := []struct {
		kit          string
		before, want any
	}{
		{"https://h.example/r/catalyst-kit", true, nil},
		{"http://h.example/r/catalyst-kit", nil, true},
	}
	for _, tc := range cases {
		obj, _, err := readCatalog(moveCatalog("oci://h.example/r/catalyst-kit", "2.2.0", ""))
		if err != nil {
			t.Fatal(err)
		}
		spec := obj["spec"].(map[string]any)
		delete(spec, "insecure")
		if tc.before != nil {
			spec["insecure"] = tc.before
		}
		out, err := rewriteCatalog(obj, "2.3.0", tc.kit, "", "c")
		if err != nil {
			t.Fatal(err)
		}
		got, tag, err := readCatalog(out)
		if err != nil {
			t.Fatal(err)
		}
		if tag != "2.3.0" || field(got, "spec", "insecure") != tc.want {
			t.Errorf("%s: tag %q insecure %v, want 2.3.0 and %v", tc.kit, tag, field(got, "spec", "insecure"), tc.want)
		}
	}
}

const firstBootTemplate = "../../../../../../infra/providers/_shared/cloudinit-control-plane.tftpl"

// The template lines of first boot's catalogue this render evaluates; any
// other expression fails the render.
const (
	tplFor    = `%{ for u in [coalesce(lookup(variables, "CATALOG_URL", ""), "${variables["REGISTRY_SCHEME"]}://${variables["REGISTRY_HOST"]}/${variables["REGISTRY_PATH_RELEASE"]}/catalyst-kit")] ~}`
	tplIf     = `%{ if startswith(u, "http://") ~}`
	tplOwn    = `%{ if lookup(variables, "SOVEREIGN_CONSUME", "") == "local" ~}`
	tplEndif  = `%{ endif ~}`
	tplEndfor = `%{ endfor ~}`
	tplURL    = `${trimprefix(trimprefix(u, "https://"), "http://")}`
	tplTag    = `${variables["RELEASE_VERSION"] != "" ? variables["RELEASE_VERSION"] : "RELEASE_VERSION-is-empty"}`
)

// firstBootCatalog renders the OCIRepository flux-system/catalog of first
// boot for vars as the template file does: a directive line closed by ~}
// leaves nothing, and the heredoc loses comment lines and six columns.
func firstBootCatalog(t *testing.T, vars map[string]string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(firstBootTemplate)
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	start := strings.Index(src, "      apiVersion: source.toolkit.fluxcd.io/v1\n      kind: OCIRepository\n")
	if start < 0 {
		t.Fatal("first boot renders no OCIRepository")
	}
	end := strings.Index(src[start:], "      ---\n")
	if end < 0 {
		t.Fatal("first boot's OCIRepository has no end")
	}
	u := cmp.Or(vars[catalogURLName], vars["REGISTRY_SCHEME"]+"://"+vars["REGISTRY_HOST"]+"/"+vars["REGISTRY_PATH_RELEASE"]+"/catalyst-kit")
	var out strings.Builder
	keep := true
	for _, line := range strings.SplitAfter(src[start:start+end], "\n") {
		switch strings.TrimSpace(line) {
		case tplFor, tplEndfor:
			continue
		case tplIf:
			keep = strings.HasPrefix(u, "http://")
			continue
		case tplOwn:
			keep = vars["SOVEREIGN_CONSUME"] == "local"
			continue
		case tplEndif:
			keep = true
			continue
		}
		if !keep {
			continue
		}
		line = strings.ReplaceAll(line, tplURL, strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://"))
		line = strings.ReplaceAll(line, tplTag, cmp.Or(vars["RELEASE_VERSION"], "RELEASE_VERSION-is-empty"))
		if strings.Contains(line, "${") || strings.Contains(line, "%{") {
			t.Fatalf("first boot's catalogue holds an expression this render does not evaluate: %q", line)
		}
		out.WriteString(line)
	}
	s := regexp.MustCompile(`(?m)^[ ]*#( |$).*\n`).ReplaceAllString(out.String(), "")
	s = regexp.MustCompile(`(?m)^      `).ReplaceAllString(s, "")
	var obj map[string]any
	if err := yaml.Unmarshal([]byte(s), &obj); err != nil {
		t.Fatalf("first boot's catalogue %q: %v", s, err)
	}
	return obj
}

func TestReleaseCatalogIsFirstBootsRender(t *testing.T) {
	t.Parallel()
	registry := map[string]string{"REGISTRY_SCHEME": "https", "REGISTRY_HOST": "harbor.example.test", "REGISTRY_PATH_RELEASE": "openova-io/release"}
	own := map[string]string{"REGISTRY_SCHEME": "https", "REGISTRY_HOST": "registry.own.example.test", "REGISTRY_PATH_RELEASE": "openova-io/release", "SOVEREIGN_CONSUME": "local"}
	plain := map[string]string{"REGISTRY_SCHEME": "http", "REGISTRY_HOST": "10.0.0.9:5000", "REGISTRY_PATH_RELEASE": "openova-io/release"}
	staged := map[string]string{"REGISTRY_SCHEME": "https", "REGISTRY_HOST": "harbor.example.test", "REGISTRY_PATH_RELEASE": "openova-io/release",
		catalogURLName: "https://harbor.example.test/openova-io/release-candidates/catalyst-kit"}
	// The kit at the origin registry of the region's provider, as the parent
	// hands it: not the region's REGISTRY_HOST, and read as it is written.
	atOrigin := func(origin string) map[string]string {
		url := origin + "/proxy-ghcr/openova-io/release-candidates/catalyst-kit"
		vars := map[string]string{"REGISTRY_SCHEME": "https", "REGISTRY_HOST": "ghcr.io", "REGISTRY_PATH_RELEASE": "openova-io/release", catalogURLName: url}
		if got := regionKitURL(vars); got != url {
			t.Errorf("the kit address of an upgrade is %q, want the one of first boot, %q", got, url)
		}
		return vars
	}
	for name, tc := range map[string]struct {
		vars     map[string]string
		from, to string
	}{
		"a release registry":            {registry, "2.2.0", "2.3.0"},
		"a registry over plain http":    {plain, "2.2.0", "2.3.0"},
		"an independent Sovereign":      {own, "2.2.0", "2.3.0"},
		"the candidates":                {staged, "20261115T080000Z-1234567", testCandidate},
		"the first move of a Sovereign": {registry, "", "2.3.0"},
		"an origin over plain http":     {atOrigin("http://10.0.0.9:5000"), "20261115T080000Z-1234567", testCandidate},
		"an origin over https":          {atOrigin("https://origin.example.test"), "20261115T080000Z-1234567", testCandidate},
	} {
		t.Run(name, func(t *testing.T) {
			at := func(v string) map[string]any {
				vars := map[string]string{"RELEASE_VERSION": v}
				for k, x := range tc.vars {
					vars[k] = x
				}
				return firstBootCatalog(t, vars)
			}
			seeded := at(tc.from)
			seeded["metadata"].(map[string]any)["labels"] = map[string]any{"app.kubernetes.io/managed-by": "flux"}
			b, err := rewriteCatalog(seeded, tc.to, regionKitURL(tc.vars), tc.from, "cid")
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := readCatalog(b)
			if err != nil {
				t.Fatal(err)
			}
			meta := got["metadata"].(map[string]any)
			delete(meta, "annotations")
			delete(meta, "labels")
			if want := at(tc.to); !reflect.DeepEqual(got, want) {
				t.Fatalf("the committed catalogue\n%v\nis not first boot's render\n%v", got, want)
			}
		})
	}
}

// TestRegionKitURLAfterTheFlip: a region that consumes its own registry reads
// the kit there and no candidate, although its document keeps CATALOG_URL.
func TestRegionKitURLAfterTheFlip(t *testing.T) {
	t.Parallel()
	vars := map[string]string{"REGISTRY_SCHEME": "https", "REGISTRY_HOST": "harbor.own.example.test", "REGISTRY_PATH_RELEASE": "openova-io/release",
		"SOVEREIGN_CONSUME": "local", catalogURLName: "https://origin.example.test/proxy-ghcr/openova-io/release-candidates/catalyst-kit"}
	if got, want := regionKitURL(vars), "https://harbor.own.example.test/openova-io/release/catalyst-kit"; got != want {
		t.Errorf("the kit address after the flip is %q, want %q", got, want)
	}
	if got := firstBootKitURL(vars); got != "" {
		t.Errorf("a flipped region still offers candidates at %q", got)
	}
}

func TestReleaseStatusShowsEachRegion(t *testing.T) {
	t.Parallel()
	f := newMove(t, map[string]moveRegion{
		"alpha": {tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.3.0", flux: appliedAt("2.3.0")},
		"beta": {tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.2.0",
			flux: fluxStatus{"False", "VerificationError", "2.2.0@sha256:aa", "True", "2.2.0@sha256:bb", nil}},
	}, false)
	want := map[string]regionState{
		"alpha": {Region: "alpha", Tag: "2.3.0", Running: "2.3.0", Phase: phaseApplied,
			Catalog: fluxState{Ready: "True", Reason: "Succeeded", Message: "m", Revision: "2.3.0@sha256:aa"},
			Kit:     fluxState{Ready: "True", Reason: "r", Message: "m", Revision: "2.3.0@sha256:aa"}},
		"beta": {Region: "beta", Tag: "2.3.0", Running: "2.2.0", Phase: phaseFailed,
			Catalog: fluxState{Ready: "False", Reason: "VerificationError", Message: "m", Revision: "2.2.0@sha256:aa"},
			Kit:     fluxState{Ready: "True", Reason: "r", Message: "m", Revision: "2.2.0@sha256:bb"}},
	}
	if got := statusRegions(t, f.rt); !reflect.DeepEqual(got, want) {
		t.Fatalf("regions %+v, want %+v", got, want)
	}

	f = newMove(t, map[string]moveRegion{"alpha": {tag: "2.3.0", version: "2.3.0", running: "2.3.0", flux: appliedAt("2.3.0")},
		"beta": {version: "2.3.0", noCatalog: true}}, false)
	if got := statusRegions(t, f.rt)["beta"]; got.Error == "" || got.Phase != "" {
		t.Fatalf("a region without a catalogue shows %+v, want its error", got)
	}
}

func statusRegions(t *testing.T, rt *ReleaseRoute) map[string]regionState {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereign/release", nil)
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, admin))
	w := httptest.NewRecorder()
	rt.Status(w, req)
	var view struct {
		Regions []regionState `json:"regions"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &view) != nil {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	out := map[string]regionState{}
	for _, r := range view.Regions {
		out[r.Region] = r
	}
	return out
}

func TestFluxRead(t *testing.T) {
	t.Parallel()
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path
		_, _ = w.Write([]byte(`{"status":{}}`))
	}))
	defer srv.Close()
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	b, err := fluxRead(context.Background(), cs, catalogAPIPath)
	if err != nil || string(b) != `{"status":{}}` || asked != catalogAPIPath {
		t.Fatalf("read %q from %q: %v", b, asked, err)
	}
}

// TestVerifyKit holds that the production check reads a region's registry
// with the region's login and trusts its chain.
func TestVerifyKit(t *testing.T) {
	t.Parallel()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	key := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	var srv *httptest.Server
	var logins []string
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			user, pw, _ := r.BasicAuth()
			logins = append(logins, user+":"+pw)
			_, _ = w.Write([]byte(`{"token":"t"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer t" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")

	err = verifyKit(context.Background(), "https", host, "openova-io/release/catalyst-kit", "2.3.0",
		registryLogin{user: "robot", password: "pw", chain: pinChain()}, key)
	var rr *provisioner.ReleaseRefusal
	if !errors.As(err, &rr) || rr.Code != "release-not-in-registry" || !reflect.DeepEqual(logins, []string{"robot:pw"}) {
		t.Fatalf("err %v, logins %v: want the kit read with the login and found absent", err, logins)
	}

	err = verifyKit(context.Background(), "https", host, "openova-io/release/catalyst-kit", "2.3.0", registryLogin{}, key)
	if !errors.As(err, &rr) || rr.Code != "release-not-verified" {
		t.Fatalf("err %v: without the chain the registry is not trusted", err)
	}
}
