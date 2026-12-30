// kubeconfig_region_test.go: the kubeconfig routes take only a region of the
// record and only a kubeconfig that carries its credentials itself, and the
// post-back bearer ends with the hand-over.
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// refusedKubeconfigs are complete documents that differ from the accepted one
// only in where the credential comes from.
func refusedKubeconfigs() map[string]string {
	user := func(block string) string {
		return strings.Replace(completeKubeconfigSameCluster, "    token: fake-token\n", block, 1)
	}
	return map[string]string{
		"exec":               user("    exec:\n      apiVersion: client.authentication.k8s.io/v1\n      command: some-program\n      interactiveMode: Never\n"),
		"auth-provider":      user("    auth-provider:\n      name: some-provider\n"),
		"tokenFile":          user("    tokenFile: /some/file\n"),
		"client-certificate": user("    client-certificate: /some/file\n    client-key: /some/file\n"),
		"ca file": strings.Replace(completeKubeconfigSameCluster, "  name: c\ncontexts",
			"    certificate-authority: /some/file\n  name: c\ncontexts", 1),
	}
}

// tree lists every file under the folders, with its size.
func tree(t *testing.T, dirs ...string) []string {
	t.Helper()
	var out []string
	for _, d := range dirs {
		if err := filepath.Walk(d, func(p string, fi os.FileInfo, err error) error {
			if err == nil && !fi.IsDir() {
				out = append(out, p)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func withRegion(r *http.Request, region string) *http.Request {
	r.URL.RawQuery = url.Values{"region": {region}}.Encode()
	return r
}

func setRegions(t *testing.T, h *Handler, id string, names ...string) *Deployment {
	t.Helper()
	val, ok := h.deployments.Load(id)
	if !ok {
		t.Fatalf("no record %s", id)
	}
	dep := val.(*Deployment)
	dep.mu.Lock()
	defer dep.mu.Unlock()
	for _, n := range names {
		dep.Request.Regions = append(dep.Request.Regions, provisioner.RegionSpec{CloudRegion: n})
	}
	return dep
}

// The region values no route may accept, with the answer each gets.
var foreignRegions = map[string]int{
	"three":             http.StatusNotFound,
	"hel1-7":            http.StatusNotFound,
	"../hel1":           http.StatusBadRequest,
	"x/../../elsewhere": http.StatusBadRequest,
	"*":                 http.StatusBadRequest,
	"HEL1":              http.StatusBadRequest,
}

func TestKubeconfigRoutesTakeOnlyARegionOfTheRecord(t *testing.T) {
	h, dir, id, bearer := makePutFixture(t, "phase1-watching")
	setRegions(t, h, id, "fsn1", "hel1")
	// A file beside the folder and a file of another record: neither is served.
	for _, p := range []string{filepath.Join(dir, "other.yaml"), filepath.Join(dir, id+"-three.yaml")} {
		if err := os.WriteFile(p, []byte(validKubeconfigYAML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := tree(t, filepath.Dir(dir))

	for region, want := range foreignRegions {
		w := httptest.NewRecorder()
		h.GetKubeconfig(w, withRegion(getReq(t, id), region))
		if w.Code != want || strings.Contains(w.Body.String(), "TESTxCAxMARKERxx") {
			t.Errorf("GET region %q: %d %s, want %d", region, w.Code, w.Body, want)
		}
		w = httptest.NewRecorder()
		h.PutKubeconfig(w, withRegion(putReq(t, id, bearer, []byte(validKubeconfigYAML)), region))
		if w.Code != want {
			t.Errorf("PUT region %q: %d %s, want %d", region, w.Code, w.Body, want)
		}
	}
	if after := tree(t, filepath.Dir(dir)); !slices.Equal(before, after) {
		t.Fatalf("a refused call changed the files:\n%v\n%v", before, after)
	}

	w := httptest.NewRecorder()
	h.PutKubeconfig(w, withRegion(putReq(t, id, bearer, []byte(validKubeconfigYAML)), "hel1-1"))
	if w.Code/100 != 2 {
		t.Fatalf("PUT of an own region: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	h.GetKubeconfig(w, withRegion(getReq(t, id), "hel1"))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "TESTxCAxMARKERxx") {
		t.Fatalf("GET of an own region: %d %s", w.Code, w.Body)
	}
}

func TestPutKubeconfig_RefusesAProgramOrAFile(t *testing.T) {
	for name, doc := range refusedKubeconfigs() {
		for _, region := range []string{"", "hel1-1"} {
			t.Run(name+"/"+region, func(t *testing.T) {
				h, dir, id, bearer := makePutFixture(t, "phase1-watching")
				setRegions(t, h, id, "fsn1", "hel1")
				r := putReq(t, id, bearer, []byte(doc))
				if region != "" {
					withRegion(r, region)
				}
				w := httptest.NewRecorder()
				h.PutKubeconfig(w, r)
				if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "kubeconfig-refused") {
					t.Errorf("%d %s, want 422 kubeconfig-refused", w.Code, w.Body)
				}
				if files := tree(t, dir); len(files) != 0 {
					t.Errorf("a refused kubeconfig was stored: %v", files)
				}
			})
		}
	}
}

func TestSecondaryKubeconfig_RegionAndDocument(t *testing.T) {
	const token = "right"
	post := func(t *testing.T, body map[string]string) (*httptest.ResponseRecorder, []string) {
		t.Helper()
		dir := t.TempDir()
		h := newCompletenessTestHandler(t, dir)
		h.deployments.Store("dep-1", &Deployment{ID: "dep-1", kubeconfigBearerHash: deploymentbearer.Hash(token),
			Request: provisioner.Request{Regions: []provisioner.RegionSpec{{CloudRegion: "fsn1"}, {CloudRegion: "hel1"}}}})
		body["deploymentId"] = "dep-1"
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/secondary-kubeconfig", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.HandleSovereignSecondaryKubeconfig(w, r)
		return w, tree(t, dir)
	}
	for region := range foreignRegions {
		if w, files := post(t, map[string]string{"regionKey": region, "kubeconfigYaml": completeKubeconfigSameCluster}); w.Code/100 != 4 || len(files) != 0 {
			t.Errorf("region %q: %d %s, files %v", region, w.Code, w.Body, files)
		}
	}
	for name, doc := range refusedKubeconfigs() {
		for field, body := range map[string]map[string]string{
			"region": {"regionKey": "hel1-1", "kubeconfigYaml": doc},
			"peer":   {"regionKey": "hel1-1", "kubeconfigYaml": completeKubeconfigSameCluster, "peerKubeconfig": doc},
		} {
			if w, files := post(t, body); w.Code != http.StatusUnprocessableEntity || len(files) != 0 {
				t.Errorf("%s as %s kubeconfig: %d %s, files %v", name, field, w.Code, w.Body, files)
			}
		}
	}
	if w, files := post(t, map[string]string{"regionKey": "hel1-1", "kubeconfigYaml": completeKubeconfigSameCluster}); w.Code != http.StatusCreated || len(files) == 0 {
		t.Errorf("an own region with a complete kubeconfig: %d %s", w.Code, w.Body)
	}
}

// A file that is on the disk already is held to the same rule by its readers.
func TestStoredKubeconfigThatNamesAProgramIsNotDelivered(t *testing.T) {
	doc := refusedKubeconfigs()["exec"]

	// A fresh Sovereign per case: a complete Secret of an earlier run is kept.
	deliver := func(t *testing.T, stored string) (int, error) {
		t.Helper()
		h, deps, dir := newSecondaryKubeconfigFixture(t, 2)
		var id, region string
		h.deployments.Range(func(_, v any) bool {
			dep := v.(*Deployment)
			id, region = dep.ID, dep.Request.Regions[1].CloudRegion+"-1"
			return false
		})
		writeSecondaryKubeconfig(t, dir, id, region)
		if stored != "" {
			if err := os.WriteFile(filepath.Join(dir, id+"-"+region+".yaml"), []byte(stored), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return h.materializeSecondaryKubeconfigsSecret(context.Background(), deps)
	}
	t.Run("cutover Secret", func(t *testing.T) {
		if n, err := deliver(t, ""); err != nil || n != 1 {
			t.Fatalf("a complete kubeconfig: delivered %d, %v; want 1", n, err)
		}
		if n, err := deliver(t, doc); err == nil {
			t.Fatalf("delivered %d kubeconfigs, want a refusal", n)
		}
	})

	t.Run("start-up scan", func(t *testing.T) {
		dir := t.TempDir()
		h := newCompletenessTestHandler(t, dir)
		t.Setenv("SOVEREIGN_FQDN", "sovereign.example")
		if err := os.WriteFile(filepath.Join(dir, "dep-1-hel1-1.yaml"), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		var logged bytes.Buffer
		h.SelfHealSecondaryKubeconfigsOnDisk(slog.New(slog.NewTextHandler(&logged, nil)))
		if !strings.Contains(logged.String(), "secondary-kubeconfig self-heal: skipped") {
			t.Errorf("the refused file was not skipped: %s", logged.String())
		}
	})
}

func TestPostBackBearerEndsWithTheHandover(t *testing.T) {
	h, dir, id, bearer := makePutFixture(t, "phase1-watching")
	h.SetHandoverSigner(loadTestSigner(t))
	dep := setRegions(t, h, id, "fsn1", "hel1")
	dep.OwnerEmail = "owner@example.com"

	put := func(region string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.PutKubeconfig(w, withRegion(putReq(t, id, bearer, []byte(validKubeconfigYAML)), region))
		return w
	}
	if w := put("hel1-1"); w.Code/100 != 2 {
		t.Fatalf("before the hand-over: %d %s", w.Code, w.Body)
	}
	before := tree(t, dir)

	locked(dep, func() { dep.Status = "ready" })
	h.fireHandover(dep)

	dep.mu.Lock()
	fired, hash := dep.Result.HandoverFiredAt, dep.kubeconfigBearerHash
	dep.mu.Unlock()
	if fired == nil || hash != "" {
		t.Fatalf("after the hand-over: fired %v, bearer hash empty %v", fired, hash == "")
	}
	if w := put("hel1-0"); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "no-bearer-hash") {
		t.Errorf("after the hand-over: %d %s, want 403 no-bearer-hash", w.Code, w.Body)
	}
	w := httptest.NewRecorder()
	h.PutCloudInitLog(w, putReq(t, id, bearer, []byte("a log")))
	if w.Code != http.StatusForbidden {
		t.Errorf("the log route after the hand-over: %d %s, want 403", w.Code, w.Body)
	}
	if after := tree(t, dir); !slices.Equal(before, after) {
		t.Errorf("a refused call changed the files: %v, %v", before, after)
	}
}

// A record written before this rule, or by the parent, gives no bearer back
// when it is read again after the hand-over.
func TestHandedOverRecordCarriesNoBearer(t *testing.T) {
	now := time.Now().UTC()
	for name, c := range map[string]struct {
		result *provisioner.Result
		want   string
	}{
		"no result yet":      {nil, "hash"},
		"before":             {&provisioner.Result{}, "hash"},
		"hand-over fired":    {&provisioner.Result{HandoverFiredAt: &now}, ""},
		"hand-over complete": {&provisioner.Result{HandoverCompletedAt: &now}, ""},
	} {
		if got := fromRecord(store.Record{ID: "d", Result: c.result, KubeconfigBearerHash: "hash"}).kubeconfigBearerHash; got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestDeploymentImportDropsTheBearer(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithStoreAndKubeconfigsDir(silentLogger(), &fakePDM{}, st, t.TempDir())
	t.Setenv("CATALYST_OTECH_FQDN", "sovereign.example")
	raw, _ := json.Marshal(store.Record{ID: "dep-1", Status: "ready", KubeconfigBearerHash: "hash",
		Request: store.RedactedRequest{SovereignFQDN: "sovereign.example"}})
	w := httptest.NewRecorder()
	h.HandleDeploymentImport(w, httptest.NewRequest(http.MethodPost, "/api/v1/internal/deployments/import", bytes.NewReader(raw)))
	if w.Code/100 != 2 {
		t.Fatalf("import: %d %s", w.Code, w.Body)
	}
	rec, err := st.Load("dep-1")
	if err != nil || rec.KubeconfigBearerHash != "" {
		t.Errorf("stored bearer hash %q, err %v; want none", rec.KubeconfigBearerHash, err)
	}
}
