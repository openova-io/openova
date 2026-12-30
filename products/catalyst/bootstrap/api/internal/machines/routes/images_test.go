package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

const (
	fqdn   = "t1.omani.works"
	ubuntu = `{"refs":{"native":"img-ubuntu"},"os_family":"ubuntu","os_version":"24.04","arch":"x86_64","default_user":"ubuntu"}`
)

var (
	owner  = &auth.Claims{Email: "owner@example.test", Tier: "owner"}
	member = &auth.Claims{Email: "dev@example.test", Tier: "developer"}
)

func regionPath(id string) string { return "clusters/" + fqdn + "/regions/" + id + "/" + File }

// catalogueFile renders the catalogue's file holding the given images JSON,
// its document indented by two spaces as the routes write it.
func catalogueFile(t *testing.T, images string) []byte {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(images), &v); err != nil {
		t.Fatal(err)
	}
	text, err := json.MarshalIndent(map[string]any{"machine_images": v}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b, err := yaml.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": ConfigMapName, "namespace": Namespace},
		"data":     map[string]string{DataKey: string(text) + "\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fleet returns a fleet repository with region folders alpha and beta; with
// images non-empty both hold that catalogue, otherwise another file only.
func fleet(t *testing.T, images string) *fake.Writer {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	for _, id := range []string{"alpha", "beta"} {
		if images == "" {
			w.Put(FleetRepo, "clusters/"+fqdn+"/regions/"+id+"/kustomization.yaml", []byte("resources: []\n"))
			continue
		}
		w.Put(FleetRepo, regionPath(id), catalogueFile(t, images))
	}
	return w
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

func counting(m map[string]int, err error) func([]string) (map[string]int, error) {
	return func([]string) (map[string]int, error) { return m, err }
}

func serve(t *testing.T, im *Images, method, path, body string, claims *auth.Claims, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	r.Get("/api/v1/sovereign/machine-images", im.Get)
	r.Put("/api/v1/sovereign/machine-images/{name}", im.Put)
	r.Delete("/api/v1/sovereign/machine-images/{name}", im.Delete)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	s, _ := out["error"].(string)
	return s
}

// regionDoc reads a region's catalogue file and returns it as a ConfigMap.
func regionDoc(t *testing.T, w *fake.Writer, id string) (map[string]any, map[string]any) {
	t.Helper()
	raw, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, regionPath(id))
	if err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	var cm map[string]any
	if err := yaml.Unmarshal(raw, &cm); err != nil {
		t.Fatal(err)
	}
	data, _ := cm["data"].(map[string]any)
	var doc map[string]any
	if err := json.Unmarshal([]byte(data[DataKey].(string)), &doc); err != nil {
		t.Fatalf("data key: %v", err)
	}
	return cm, doc["machine_images"].(map[string]any)
}

func TestGetListsImagesWithCountsAndVersion(t *testing.T) {
	w := fleet(t, `{"ubuntu-24.04":`+ubuntu+`,"debian-12":{"refs":{"native":"d","local":"l"},"os_family":"debian","os_version":"12","arch":"arm64","default_user":"debian"}}`)
	im := &Images{Git: w, FQDN: fqdn, Machines: counting(map[string]int{"ubuntu-24.04": 2}, nil)}
	rec := serve(t, im, http.MethodGet, "/api/v1/sovereign/machine-images", "", member, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body)
	}
	_, sha, _ := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, regionPath("alpha"))
	if got := rec.Header().Get("ETag"); got != `"`+sha+`"` {
		t.Errorf("ETag = %q, want the blob SHA %q", got, sha)
	}
	var out struct{ Images []Image }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	want := []Image{
		{Name: "debian-12", OSFamily: "debian", OSVersion: "12", Arch: "arm64", DefaultUser: "debian", Implementations: []string{"local", "native"}},
		{Name: "ubuntu-24.04", OSFamily: "ubuntu", OSVersion: "24.04", Arch: "x86_64", DefaultUser: "ubuntu", Implementations: []string{"native"}, InUseBy: 2},
	}
	g, _ := json.Marshal(out.Images)
	x, _ := json.Marshal(want)
	if string(g) != string(x) {
		t.Errorf("images = %s, want %s", g, x)
	}
}

func TestGetRefusesWhatItCannotMeasure(t *testing.T) {
	cases := []struct {
		name     string
		w        func(t *testing.T) gitwrite.Writer
		machines func([]string) (map[string]int, error)
		code     int
		err      string
	}{
		{"region folders not all counted", func(t *testing.T) gitwrite.Writer { return fleet(t, `{"u":`+ubuntu+`}`) }, counting(nil, notCounted("2 region folder(s) and 1 synced region cluster(s)")), 503, "not-counted"},
		{"catalogue file absent", func(t *testing.T) gitwrite.Writer { return fleet(t, "") }, counting(nil, nil), 503, "catalogue-missing"},
		{"no region folder", func(t *testing.T) gitwrite.Writer { w := fake.New(); t.Cleanup(w.Close); return w }, counting(nil, nil), 503, "catalogue-missing"},
		{"machines not countable", func(t *testing.T) gitwrite.Writer { return fleet(t, `{"u":`+ubuntu+`}`) }, counting(nil, errors.New("cluster alpha: not synced")), 503, "machines-unavailable"},
		{"no machine counter", func(t *testing.T) gitwrite.Writer { return fleet(t, `{"u":`+ubuntu+`}`) }, nil, 503, "machines-unavailable"},
		{"git not configured", func(*testing.T) gitwrite.Writer { return nil }, counting(nil, nil), 503, "git-not-configured"},
		{"entry against the schema", func(t *testing.T) gitwrite.Writer { return fleet(t, `{"u":{"refs":{}}}`) }, counting(nil, nil), 409, "bad-document"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			im := &Images{Git: c.w(t), FQDN: fqdn, Machines: c.machines}
			rec := serve(t, im, http.MethodGet, "/api/v1/sovereign/machine-images", "", member, nil)
			if rec.Code != c.code || errCode(t, rec) != c.err {
				t.Fatalf("GET = %d %s, want %d %s", rec.Code, rec.Body, c.code, c.err)
			}
		})
	}
}

func TestFileThatIsNotTheCatalogue(t *testing.T) {
	// Each file differs from a valid catalogue file in one point only.
	file := func(apiVersion, kind, name, key, data string) string {
		return "apiVersion: " + apiVersion + "\nkind: " + kind + "\nmetadata: {name: " + name + "}\ndata: {" + key + ": '" + data + "'}\n"
	}
	empty := `{"machine_images":{}}`
	for _, c := range []struct{ name, raw, detail string }{
		{"not YAML", "a: [", "not YAML"},
		{"other apiVersion", file("v2", "ConfigMap", ConfigMapName, DataKey, empty), "not the ConfigMap " + ConfigMapName},
		{"other kind", file("v1", "Secret", ConfigMapName, DataKey, empty), "not the ConfigMap " + ConfigMapName},
		{"other name", file("v1", "ConfigMap", "other", DataKey, empty), "not the ConfigMap " + ConfigMapName},
		{"no data key", file("v1", "ConfigMap", ConfigMapName, "x", empty), "no data key " + DataKey},
		{"data key not JSON", file("v1", "ConfigMap", ConfigMapName, DataKey, "nope"), "is not a JSON object"},
		{"data key null", file("v1", "ConfigMap", ConfigMapName, DataKey, "null"), "is not a JSON object"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := fake.New()
			t.Cleanup(w.Close)
			w.Put(FleetRepo, regionPath("alpha"), []byte(c.raw))
			im := &Images{Git: w, FQDN: fqdn, Machines: counting(nil, nil)}
			for _, m := range []string{http.MethodGet, http.MethodPut} {
				rec := serve(t, im, m, "/api/v1/sovereign/machine-images/u", ubuntu, owner, nil)
				if m == http.MethodGet {
					rec = serve(t, im, m, "/api/v1/sovereign/machine-images", "", owner, nil)
				}
				if rec.Code != http.StatusConflict || errCode(t, rec) != "bad-document" || !strings.Contains(rec.Body.String(), c.detail) {
					t.Errorf("%s = %d %s, want 409 bad-document saying %q", m, rec.Code, rec.Body, c.detail)
				}
			}
		})
	}
	if _, _, err := parseFile(catalogueFile(t, `{}`)); err != nil {
		t.Errorf("parseFile of a valid catalogue file: %v", err)
	}
}

func TestPutWritesEveryRegionInOneCommit(t *testing.T) {
	w := fleet(t, "")
	before := len(w.Commits())
	im := &Images{Git: w, FQDN: fqdn, Machines: counting(nil, errors.New("not needed for a new image"))}
	rec := serve(t, im, http.MethodPut, "/api/v1/sovereign/machine-images/ubuntu-24.04", ubuntu, owner, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	commits := w.Commits()
	if len(commits) != before+1 {
		t.Fatalf("commits = %d, want one more than %d", len(commits), before)
	}
	last := commits[len(commits)-1]
	if strings.Join(last.Paths, ",") != regionPath("alpha")+","+regionPath("beta") {
		t.Errorf("commit paths = %v, want both region files", last.Paths)
	}
	if !strings.HasPrefix(last.Message, "machine-images: set ubuntu-24.04\n") || last.Author.Email != owner.Email {
		t.Errorf("commit message %q author %q", last.Message, last.Author)
	}
	var out struct {
		Commit string
		Paths  []string
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Commit != last.SHA || strings.Join(out.Paths, ",") != regionPath("alpha")+","+regionPath("beta") {
		t.Errorf("answer = %s, want commit %s and both region files", rec.Body, last.SHA)
	}
	for _, id := range []string{"alpha", "beta"} {
		cm, images := regionDoc(t, w, id)
		meta := cm["metadata"].(map[string]any)
		labels, _ := meta["labels"].(map[string]any)
		ann, _ := meta["annotations"].(map[string]any)
		if meta["namespace"] != Namespace || meta["name"] != ConfigMapName {
			t.Errorf("%s: metadata = %v", id, meta)
		}
		if labels[intent.ManagedByLabel] != intent.ManagedByValue {
			t.Errorf("%s: labels = %v, want %s=%s", id, labels, intent.ManagedByLabel, intent.ManagedByValue)
		}
		cid, _ := ann[intent.ChangeIDAnnotation].(string)
		if ann[substituteAnnotation] != "disabled" || len(cid) != 26 || !strings.Contains(last.Message, "Change-Id: "+cid) {
			t.Errorf("%s: annotations = %v, message %q", id, ann, last.Message)
		}
		var want any
		_ = json.Unmarshal([]byte(ubuntu), &want)
		if e, _ := json.Marshal(images["ubuntu-24.04"]); string(e) != string(must(json.Marshal(want))) {
			t.Errorf("%s: entry = %s, want %s", id, e, ubuntu)
		}
	}
}

func TestPutVersionChecks(t *testing.T) {
	w := fleet(t, `{"u":`+ubuntu+`}`)
	_, sha, _ := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, regionPath("alpha"))
	im := &Images{Git: w, FQDN: fqdn, Machines: counting(nil, nil)}
	body := strings.Replace(ubuntu, "x86_64", "arm64", 1)
	rec := serve(t, im, http.MethodPut, "/api/v1/sovereign/machine-images/u", body, owner, map[string]string{"If-Match": `"0000"`})
	if rec.Code != http.StatusConflict || errCode(t, rec) != "conflict" {
		t.Fatalf("stale If-Match = %d %s, want 409 conflict", rec.Code, rec.Body)
	}
	rec = serve(t, im, http.MethodPut, "/api/v1/sovereign/machine-images/u", body, owner, map[string]string{"If-Match": `W/"` + sha + `"`})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("current If-Match = %d %s, want 202", rec.Code, rec.Body)
	}
}

// racing writes one region's file as another writer just before the commit.
type racing struct {
	*fake.Writer
	t      *testing.T
	region string
}

func (r racing) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	r.Put(FleetRepo, regionPath(r.region), catalogueFile(r.t, `{}`))
	return r.Writer.Commit(ctx, c)
}

func TestPutRefusesWhenTheCatalogueChangedSinceRead(t *testing.T) {
	// Every region's copy is conditional, the first one and the last one.
	for _, raced := range []string{"alpha", "beta"} {
		t.Run(raced, func(t *testing.T) {
			w := fleet(t, `{"u":`+ubuntu+`}`)
			im := &Images{Git: racing{w, t, raced}, FQDN: fqdn, Machines: counting(nil, nil)}
			rec := serve(t, im, http.MethodPut, "/api/v1/sovereign/machine-images/v", ubuntu, owner, nil)
			if rec.Code != http.StatusConflict || errCode(t, rec) != "conflict" {
				t.Fatalf("PUT = %d %s, want 409 conflict", rec.Code, rec.Body)
			}
			for _, id := range []string{"alpha", "beta"} {
				if _, images := regionDoc(t, w, id); images["v"] != nil {
					t.Errorf("%s was written although the commit was refused", id)
				}
			}
		})
	}
}

// TestRegionsThatDoNotHoldTheSameFile reads every region's file: a region
// that sorts first without the file neither hides the catalogue of the
// others nor lets a write replace it, and regions holding different files
// are refused.
func TestRegionsThatDoNotHoldTheSameFile(t *testing.T) {
	debian := `{"refs":{"native":"d"},"os_family":"debian","os_version":"12","arch":"x86_64","default_user":"debian"}`
	held := `{"ubuntu-24.04":` + ubuntu + `,"debian-12":` + debian + `}`
	newRegion := func(t *testing.T) *fake.Writer {
		w := fake.New()
		t.Cleanup(w.Close)
		w.Put(FleetRepo, "clusters/"+fqdn+"/regions/alpha/kustomization.yaml", []byte("resources: []\n"))
		for _, id := range []string{"beta", "gamma"} {
			w.Put(FleetRepo, regionPath(id), catalogueFile(t, held))
		}
		return w
	}
	names := func(images map[string]any) string {
		var out []string
		for n := range images {
			out = append(out, n)
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}

	t.Run("GET reads the regions that hold the file", func(t *testing.T) {
		w := newRegion(t)
		im := &Images{Git: w, FQDN: fqdn, Machines: counting(map[string]int{}, nil)}
		rec := serve(t, im, http.MethodGet, "/api/v1/sovereign/machine-images", "", member, nil)
		_, sha, _ := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, regionPath("beta"))
		if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"`+sha+`"` || !strings.Contains(rec.Body.String(), `"debian-12"`) || !strings.Contains(rec.Body.String(), `"ubuntu-24.04"`) {
			t.Fatalf("GET = %d %s ETag %s, want 200 with both images and ETag %q", rec.Code, rec.Body, rec.Header().Get("ETag"), sha)
		}
	})
	t.Run("PUT keeps the images and creates the missing file", func(t *testing.T) {
		w := newRegion(t)
		_, sha, _ := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, regionPath("beta"))
		im := &Images{Git: w, FQDN: fqdn, Machines: counting(map[string]int{"ubuntu-24.04": 1}, nil)}
		body := strings.Replace(ubuntu, "24.04", "9", 1)
		rec := serve(t, im, http.MethodPut, "/api/v1/sovereign/machine-images/rocky-9", body, owner, map[string]string{"If-Match": `"` + sha + `"`})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("PUT = %d %s, want 202", rec.Code, rec.Body)
		}
		for _, id := range []string{"alpha", "beta", "gamma"} {
			if _, images := regionDoc(t, w, id); names(images) != "debian-12,rocky-9,ubuntu-24.04" {
				t.Errorf("%s: images = %s, want debian-12,rocky-9,ubuntu-24.04", id, names(images))
			}
		}
	})
	t.Run("DELETE finds the image and checks its use", func(t *testing.T) {
		w := newRegion(t)
		im := &Images{Git: w, FQDN: fqdn, Machines: counting(map[string]int{"ubuntu-24.04": 1}, nil)}
		rec := serve(t, im, http.MethodDelete, "/api/v1/sovereign/machine-images/ubuntu-24.04", "", owner, nil)
		if rec.Code != http.StatusConflict || errCode(t, rec) != "image-in-use" {
			t.Fatalf("DELETE of a used image = %d %s, want 409 image-in-use", rec.Code, rec.Body)
		}
		im.Machines = counting(map[string]int{}, nil)
		rec = serve(t, im, http.MethodDelete, "/api/v1/sovereign/machine-images/ubuntu-24.04", "", owner, nil)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("DELETE = %d %s, want 202", rec.Code, rec.Body)
		}
		for _, id := range []string{"alpha", "beta", "gamma"} {
			if _, images := regionDoc(t, w, id); names(images) != "debian-12" {
				t.Errorf("%s: images = %s, want debian-12", id, names(images))
			}
		}
	})
	t.Run("a region raced while the file was missing", func(t *testing.T) {
		w := newRegion(t)
		im := &Images{Git: racing{w, t, "alpha"}, FQDN: fqdn, Machines: counting(map[string]int{}, nil)}
		rec := serve(t, im, http.MethodPut, "/api/v1/sovereign/machine-images/rocky-9", ubuntu, owner, nil)
		if rec.Code != http.StatusConflict || errCode(t, rec) != "conflict" {
			t.Fatalf("PUT = %d %s, want 409 conflict", rec.Code, rec.Body)
		}
	})
	t.Run("regions holding different files", func(t *testing.T) {
		w := newRegion(t)
		w.Put(FleetRepo, regionPath("gamma"), catalogueFile(t, `{"ubuntu-24.04":`+ubuntu+`}`))
		before := len(w.Commits())
		im := &Images{Git: w, FQDN: fqdn, Machines: counting(map[string]int{}, nil)}
		for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			path := "/api/v1/sovereign/machine-images/debian-12"
			if m == http.MethodGet {
				path = "/api/v1/sovereign/machine-images"
			}
			rec := serve(t, im, m, path, debian, owner, nil)
			if rec.Code != http.StatusConflict || errCode(t, rec) != "regions-differ" || !strings.Contains(rec.Body.String(), regionPath("gamma")) {
				t.Errorf("%s = %d %s, want 409 regions-differ naming gamma", m, rec.Code, rec.Body)
			}
		}
		if len(w.Commits()) != before {
			t.Error("a commit was made although the regions differ")
		}
	})
}

func TestPutRefusesWhatTheSchemaRefuses(t *testing.T) {
	cases := map[string]struct{ name, body, where string }{
		"no refs":            {"u", `{"os_family":"ubuntu","os_version":"24.04","arch":"x86_64","default_user":"ubuntu"}`, "/machine_images/u"},
		"empty refs":         {"u", strings.Replace(ubuntu, `{"native":"img-ubuntu"}`, `{}`, 1), "/machine_images/u/refs"},
		"empty reference":    {"u", strings.Replace(ubuntu, `"img-ubuntu"`, `""`, 1), "/machine_images/u/refs/native"},
		"bad implementation": {"u", strings.Replace(ubuntu, `"native"`, `"Native"`, 1), "/machine_images/u/refs/Native"},
		"unknown field":      {"u", strings.Replace(ubuntu, `{"refs"`, `{"size":"big","refs"`, 1), "/machine_images/u"},
		"empty arch":         {"u", strings.Replace(ubuntu, `"x86_64"`, `""`, 1), "/machine_images/u/arch"},
		"bad image name":     {"Ubuntu_24", ubuntu, "/machine_images/Ubuntu_24"},
		"long image name":    {strings.Repeat("a", 64), ubuntu, "/machine_images/" + strings.Repeat("a", 64)},
		"not an object":      {"u", `"ubuntu"`, "/machine_images/u"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := fleet(t, "")
			im := &Images{Git: w, FQDN: fqdn, Machines: counting(nil, nil)}
			rec := serve(t, im, http.MethodPut, "/api/v1/sovereign/machine-images/"+c.name, c.body, owner, nil)
			var out map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			if rec.Code != http.StatusUnprocessableEntity || out["error"] != "schema-invalid" || !strings.Contains(out["detail"], c.where+": ") {
				t.Fatalf("PUT = %d %s, want 422 schema-invalid at %s", rec.Code, rec.Body, c.where)
			}
		})
	}
}

func TestPutRefusesABodyThatIsNotOneJSONValue(t *testing.T) {
	for name, body := range map[string]string{"not JSON": "{", "two values": ubuntu + ubuntu, "too large": `"` + strings.Repeat("a", maxBody) + `"`} {
		t.Run(name, func(t *testing.T) {
			im := &Images{Git: fleet(t, ""), FQDN: fqdn, Machines: counting(nil, nil)}
			rec := serve(t, im, http.MethodPut, "/api/v1/sovereign/machine-images/u", body, owner, nil)
			if rec.Code != http.StatusBadRequest || errCode(t, rec) != "bad-request" {
				t.Fatalf("PUT = %d %s, want 400 bad-request", rec.Code, rec.Body)
			}
		})
	}
}

func TestPutLongNameFitsTheCommitSummary(t *testing.T) {
	w := fleet(t, "")
	im := &Images{Git: w, FQDN: fqdn, Machines: counting(nil, nil)}
	name := strings.Repeat("a", 63)
	rec := serve(t, im, http.MethodPut, "/api/v1/sovereign/machine-images/"+name, ubuntu, owner, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("PUT = %d %s, want 202", rec.Code, rec.Body)
	}
	if got := summary("machine-images: set " + name); len(got) != maxSummary || !strings.HasSuffix(got, "...") {
		t.Errorf("summary = %q (%d)", got, len(got))
	}
}

// TestPutCombinations walks whether the image exists, how many machines name
// it, whether they can be counted, and which field the request changes.
func TestPutCombinations(t *testing.T) {
	change := map[string]func(string) string{
		"nothing": func(s string) string { return s },
		"refs":    func(s string) string { return strings.Replace(s, "img-ubuntu", "img-ubuntu-2", 1) },
		"added ref": func(s string) string {
			return strings.Replace(s, `"native":"img-ubuntu"`, `"native":"img-ubuntu","local":"l"`, 1)
		},
		"os_family":  func(s string) string { return strings.Replace(s, `"os_family":"ubuntu"`, `"os_family":"kubuntu"`, 1) },
		"os_version": func(s string) string { return strings.Replace(s, "24.04", "24.10", 1) },
		"arch":       func(s string) string { return strings.Replace(s, "x86_64", "arm64", 1) },
		"default_user": func(s string) string {
			return strings.Replace(s, `"default_user":"ubuntu"`, `"default_user":"admin"`, 1)
		},
	}
	countErr := errors.New("cluster beta: not synced")
	cases := []struct {
		exists  bool
		inUse   int
		err     error
		field   string
		code    int
		errCode string
		commits int
	}{
		{false, 3, nil, "refs", 202, "", 1},
		{false, 0, countErr, "refs", 202, "", 1},
		{true, 0, nil, "refs", 202, "", 1},
		{true, 0, nil, "os_family", 202, "", 1},
		{true, 2, nil, "refs", 409, "image-in-use", 0},
		{true, 2, nil, "added ref", 409, "image-in-use", 0},
		{true, 2, nil, "os_family", 409, "image-in-use", 0},
		{true, 2, nil, "os_version", 409, "image-in-use", 0},
		{true, 2, nil, "arch", 202, "", 1},
		{true, 2, nil, "default_user", 202, "", 1},
		{true, 2, nil, "nothing", 202, "", 0},
		{true, 0, countErr, "refs", 503, "machines-unavailable", 0},
		{true, 0, countErr, "os_version", 503, "machines-unavailable", 0},
		{true, 0, countErr, "arch", 202, "", 1},
	}
	for _, c := range cases {
		name := c.field
		if c.exists {
			name = "existing/" + name
		}
		t.Run(name, func(t *testing.T) {
			catalogue := `{"other":` + ubuntu + `}`
			if c.exists {
				catalogue = `{"other":` + ubuntu + `,"u":` + ubuntu + `}`
			}
			w := fleet(t, catalogue)
			before := len(w.Commits())
			im := &Images{Git: w, FQDN: fqdn, Machines: counting(map[string]int{"other": 3, "u": c.inUse}, c.err)}
			rec := serve(t, im, http.MethodPut, "/api/v1/sovereign/machine-images/u", change[c.field](ubuntu), owner, nil)
			if rec.Code != c.code || errCode(t, rec) != c.errCode {
				t.Fatalf("PUT = %d %s, want %d %q", rec.Code, rec.Body, c.code, c.errCode)
			}
			if got := len(w.Commits()) - before; got != c.commits {
				t.Errorf("commits = %d, want %d", got, c.commits)
			}
		})
	}
}

func TestDelete(t *testing.T) {
	countErr := errors.New("cluster alpha: list failed")
	noCounter := errors.New("the row runs with no counter at all")
	cases := []struct {
		name    string
		target  string
		inUse   int
		err     error
		code    int
		errCode string
	}{
		{"unused image", "u", 0, nil, 202, ""},
		{"used image", "u", 1, nil, 409, "image-in-use"},
		{"machines not countable", "u", 0, countErr, 503, "machines-unavailable"},
		{"region folders not all counted", "u", 0, notCounted("2 region folder(s) and 1 synced region cluster(s)"), 503, "not-counted"},
		{"no counter", "u", 0, noCounter, 503, "machines-unavailable"},
		{"absent image", "nope", 0, countErr, 404, "image-not-found"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := fleet(t, `{"other":`+ubuntu+`,"u":`+ubuntu+`}`)
			im := &Images{Git: w, FQDN: fqdn, Machines: counting(map[string]int{"other": 3, "u": c.inUse}, c.err)}
			if c.err == noCounter {
				im.Machines = nil
			}
			rec := serve(t, im, http.MethodDelete, "/api/v1/sovereign/machine-images/"+c.target, "", owner, nil)
			if rec.Code != c.code || errCode(t, rec) != c.errCode {
				t.Fatalf("DELETE = %d %s, want %d %q", rec.Code, rec.Body, c.code, c.errCode)
			}
			for _, id := range []string{"alpha", "beta"} {
				_, images := regionDoc(t, w, id)
				if gone := images["u"] == nil; gone != (c.code == 202) || images["other"] == nil {
					t.Errorf("%s: images = %v", id, images)
				}
			}
			if c.code == 202 && !strings.HasPrefix(w.Commits()[len(w.Commits())-1].Message, "machine-images: delete u\n") {
				t.Errorf("message = %q", w.Commits()[len(w.Commits())-1].Message)
			}
		})
	}
}

func TestDeleteOfAnAbsentCatalogue(t *testing.T) {
	im := &Images{Git: fleet(t, ""), FQDN: fqdn, Machines: counting(nil, nil)}
	rec := serve(t, im, http.MethodDelete, "/api/v1/sovereign/machine-images/u", "", owner, nil)
	if rec.Code != http.StatusNotFound || errCode(t, rec) != "image-not-found" {
		t.Fatalf("DELETE = %d %s, want 404", rec.Code, rec.Body)
	}
}

func TestWhoMayCallWhat(t *testing.T) {
	cases := []struct {
		method  string
		claims  *auth.Claims
		code    int
		errCode string
	}{
		{http.MethodGet, nil, 401, "unauthorized"},
		{http.MethodGet, &auth.Claims{Tier: "owner"}, 401, "unauthorized"},
		{http.MethodGet, member, 200, ""},
		{http.MethodPut, nil, 401, "unauthorized"},
		{http.MethodPut, member, 403, "forbidden"},
		{http.MethodPut, &auth.Claims{Email: "org@example.test", Tier: auth.OrgScopedTier}, 403, "forbidden"},
		{http.MethodPut, owner, 202, ""},
		{http.MethodPut, &auth.Claims{Email: "a@example.test", Tier: "admin"}, 202, ""},
		{http.MethodDelete, nil, 401, "unauthorized"},
		{http.MethodDelete, member, 403, "forbidden"},
		{http.MethodDelete, owner, 202, ""},
	}
	for _, c := range cases {
		w := fleet(t, `{"u":`+ubuntu+`}`)
		im := &Images{Git: w, FQDN: fqdn, Machines: counting(nil, nil)}
		path, body := "/api/v1/sovereign/machine-images/u", strings.Replace(ubuntu, "x86_64", "arm64", 1)
		if c.method == http.MethodGet {
			path = "/api/v1/sovereign/machine-images"
		}
		rec := serve(t, im, c.method, path, body, c.claims, nil)
		if rec.Code != c.code || errCode(t, rec) != c.errCode {
			t.Errorf("%s as %+v = %d %s, want %d %q", c.method, c.claims, rec.Code, rec.Body, c.code, c.errCode)
		}
	}
}

// failing is a fleet repository whose every read fails with err.
type failing struct {
	*fake.Writer
	err error
}

func (f failing) Read(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]byte, string, error) {
	return nil, "", f.err
}

func TestGitFailures(t *testing.T) {
	for _, c := range []struct {
		name    string
		err     error
		code    int
		errCode string
	}{
		{"server unavailable", fmt.Errorf("%w: gitea down", gitwrite.ErrUnavailable), http.StatusServiceUnavailable, "git-unavailable"},
		{"other failure", errors.New("disk full"), http.StatusInternalServerError, "git-failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			im := &Images{Git: failing{fleet(t, `{"u":`+ubuntu+`}`), c.err}, FQDN: fqdn, Machines: counting(nil, nil)}
			for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
				path := "/api/v1/sovereign/machine-images/u"
				if m == http.MethodGet {
					path = "/api/v1/sovereign/machine-images"
				}
				rec := serve(t, im, m, path, ubuntu, owner, nil)
				if rec.Code != c.code || errCode(t, rec) != c.errCode {
					t.Errorf("%s = %d %s, want %d %s", m, rec.Code, rec.Body, c.code, c.errCode)
				}
			}
		})
	}
}

// TestValidateNamesTheSameFirstCause holds the reported cause steady when
// one entry breaks two rules: the schema checker visits properties in a
// random order.
func TestValidateNamesTheSameFirstCause(t *testing.T) {
	bad := `{"machine_images":{"x":{"refs":{"native":"n"},"os_family":"ubuntu","os_version":24,"arch":7,"default_user":"ubuntu"}}}`
	var doc map[string]any
	if err := json.Unmarshal([]byte(bad), &doc); err != nil {
		t.Fatal(err)
	}
	first := ""
	for i := 0; i < 30; i++ {
		err := validate(doc)
		if err == nil {
			t.Fatal("validate accepted two wrong types")
		}
		if first == "" {
			first = err.Error()
		}
		if err.Error() != first {
			t.Fatalf("validate said %q, then %q", first, err.Error())
		}
	}
	if !strings.Contains(first, "/machine_images/x/arch") {
		t.Errorf("first cause = %q, want the lowest location /machine_images/x/arch", first)
	}
}

func TestWritesWithoutGitOrRegions(t *testing.T) {
	for _, m := range []string{http.MethodPut, http.MethodDelete} {
		im := &Images{FQDN: fqdn, Machines: counting(nil, nil)}
		rec := serve(t, im, m, "/api/v1/sovereign/machine-images/u", ubuntu, owner, nil)
		if rec.Code != http.StatusServiceUnavailable || errCode(t, rec) != "git-not-configured" {
			t.Errorf("%s without git = %d %s", m, rec.Code, rec.Body)
		}
		w := fake.New()
		t.Cleanup(w.Close)
		im.Git = w
		rec = serve(t, im, m, "/api/v1/sovereign/machine-images/u", ubuntu, owner, nil)
		if rec.Code != http.StatusServiceUnavailable || errCode(t, rec) != "catalogue-missing" {
			t.Errorf("%s without a region = %d %s", m, rec.Code, rec.Body)
		}
	}
}

func vm(image string) *unstructured.Unstructured {
	o := map[string]any{"apiVersion": "compose.openova.io/v1alpha1", "kind": "VirtualMachine", "spec": map[string]any{}}
	if image != "" {
		o["spec"] = map[string]any{"image": image}
	}
	return &unstructured.Unstructured{Object: o}
}

// cacheStub is a counter over fixed lists; cluster "broken" fails its list.
type cacheStub struct {
	lists  map[string][]*unstructured.Unstructured
	synced map[string]bool
}

func (c cacheStub) Clusters() []string {
	ids := make([]string, 0, len(c.lists))
	for id := range c.lists {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (c cacheStub) Synced() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for id := range c.lists {
		out[id] = map[string]bool{VirtualMachineKind: c.synced[id]}
	}
	return out
}

func (c cacheStub) List(id, _ string, _ labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	if id == "broken" {
		return nil, 0, errors.New("kind not registered")
	}
	return c.lists[id], 0, nil
}

func TestCountImages(t *testing.T) {
	two := cacheStub{lists: map[string][]*unstructured.Unstructured{"a": {vm("u"), vm("d"), vm("")}, "b": {vm("u")}}, synced: map[string]bool{"a": true, "b": true}}
	got, err := countImages([]string{"r1", "r2"}, two)
	if err != nil || got["u"] != 2 || got["d"] != 1 || len(got) != 2 {
		t.Errorf("counts = %v %v, want u=2 d=1", got, err)
	}
	for name, c := range map[string]struct {
		regions    []string
		cache      cacheStub
		notCounted bool
	}{
		"no cluster":                  {nil, cacheStub{}, false},
		"unsynced":                    {[]string{"r1"}, cacheStub{lists: map[string][]*unstructured.Unstructured{"a": nil, "late": nil}, synced: map[string]bool{"a": true}}, true},
		"fewer clusters than folders": {[]string{"r1", "r2", "r3"}, two, true},
		"list fails":                  {[]string{"r1"}, cacheStub{lists: map[string][]*unstructured.Unstructured{"a": nil, "broken": nil}, synced: map[string]bool{"a": true, "broken": true}}, false},
	} {
		got, err := countImages(c.regions, c.cache)
		var nc notCounted
		if err == nil || errors.As(err, &nc) != c.notCounted {
			t.Errorf("%s: counts = %v %v, want an error, not-counted %v", name, got, err, c.notCounted)
		}
	}
}

var vmGVR = schema.GroupVersionResource{Group: "compose.openova.io", Version: "v1alpha1", Resource: "virtualmachines"}

// fakeAPIServer serves the VirtualMachine list of one cluster over HTTP, the
// way an apiserver does: a list answers the items, a watch stays open until
// the client leaves. A down cluster answers 503 to every request. The routes
// package never imports the Kubernetes client (acceptance A3), so the cache
// reaches the cluster through a kubeconfig, as it does in the Sovereign.
func fakeAPIServer(t *testing.T, items []map[string]any, down bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down:
			http.Error(w, "the apiserver of the region is unreachable", http.StatusServiceUnavailable)
		case r.URL.Query().Get("watch") == "true":
			// The client asks for a watch list (sendInitialEvents): the items
			// stream as ADDED events, closed by the initial-events bookmark.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if r.URL.Query().Get("sendInitialEvents") == "true" {
				enc := json.NewEncoder(w)
				for _, it := range items {
					_ = enc.Encode(map[string]any{"type": "ADDED", "object": it})
				}
				_ = enc.Encode(map[string]any{"type": "BOOKMARK", "object": map[string]any{
					"apiVersion": vmGVR.GroupVersion().String(), "kind": "VirtualMachine",
					"metadata": map[string]any{"resourceVersion": "1", "annotations": map[string]any{"k8s.io/initial-events-end": "true"}},
				}})
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case strings.HasSuffix(r.URL.Path, "/"+vmGVR.Resource):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": vmGVR.GroupVersion().String(), "kind": "VirtualMachineList",
				"metadata": map[string]any{"resourceVersion": "1"}, "items": items,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	kc := "apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: " + srv.URL +
		"\ncontexts:\n- name: c\n  context:\n    cluster: c\n    user: u\ncurrent-context: c\nusers:\n- name: u\n  user:\n    token: t\n"
	if err := os.WriteFile(path, []byte(kc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// realCache starts an informer cache (k8scache.NewFactory) with one cluster
// per entry of clusters, each behind its own fake apiserver holding a
// VirtualMachine per image named; a cluster named in down answers 503, so its
// informer never syncs. It waits until the others have synced. The kind is
// registered here because the default kinds of the cache do not hold it (see
// the found file).
func realCache(t *testing.T, clusters map[string][]string, down ...string) *k8scache.Factory {
	t.Helper()
	reg := k8scache.NewRegistry()
	if err := reg.Add(k8scache.Kind{Name: VirtualMachineKind, GVR: vmGVR, Namespaced: true}); err != nil {
		t.Fatal(err)
	}
	refs := make([]k8scache.ClusterRef, 0, len(clusters))
	for id, images := range clusters {
		items := make([]map[string]any, 0, len(images))
		for n, image := range images {
			o := vm(image)
			o.SetName(fmt.Sprintf("vm-%d", n))
			o.SetNamespace("acme")
			o.SetResourceVersion("1")
			items = append(items, o.Object)
		}
		refs = append(refs, k8scache.ClusterRef{ID: id, KubeconfigPath: fakeAPIServer(t, items, slices.Contains(down, id))})
	}
	f, err := k8scache.NewFactory(k8scache.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: reg, Clusters: refs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		synced := 0
		for id, kinds := range f.Synced() {
			if kinds[VirtualMachineKind] && !slices.Contains(down, id) {
				synced++
			}
		}
		if synced == len(clusters)-len(down) {
			return f
		}
		if time.Now().After(deadline) {
			t.Fatalf("after 30s %d of %d clusters synced: %v", synced, len(clusters)-len(down), f.Synced())
		}
	}
}

// TestInUseCountsAgainstARealCache runs the counter Register builds on a real
// informer cache with fake clients, for a fleet of three region folders.
func TestInUseCountsAgainstARealCache(t *testing.T) {
	env := func(k string) string { return map[string]string{"SOVEREIGN_FQDN": fqdn}[k] }
	noGit := func(func(string) string) (gitwrite.Config, error) { return gitwrite.Config{}, errors.New("no token") }
	for _, c := range []struct {
		name     string
		clusters map[string][]string
		down     []string
		code     int
		errCode  string
	}{
		// The third folder's machine that names u is not in the cache.
		{"two clusters for three folders", map[string][]string{"dep": {"other"}, "dep-b": nil}, nil, 503, "not-counted"},
		{"three synced, the image unused", map[string][]string{"dep": {"other"}, "dep-b": nil, "dep-c": {""}}, nil, 202, ""},
		{"three synced, a machine of the third names it", map[string][]string{"dep": {"other"}, "dep-b": nil, "dep-c": {"u"}}, nil, 409, "image-in-use"},
		{"a child's cluster stands for no folder", map[string][]string{"dep": nil, "dep-b": nil, "child": nil}, nil, 503, "not-counted"},
		{"a child's machine is not the parent's", map[string][]string{"dep": nil, "dep-b": nil, "dep-c": nil, "child-b": {"u"}}, nil, 202, ""},
		{"a child's cluster not synced", map[string][]string{"dep": nil, "dep-b": nil, "dep-c": nil, "child": nil}, []string{"child"}, 202, ""},
		{"three clusters, the third not synced", map[string][]string{"dep": nil, "dep-b": nil, "dep-c": {"u"}}, []string{"dep-c"}, 503, "not-counted"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := realCache(t, c.clusters, c.down...)
			f.SetChildren(func() []string { return []string{"child"} })
			im := Register(chi.NewRouter(), nil, func() *k8scache.Factory { return f }, env, noGit)
			w := fake.New()
			t.Cleanup(w.Close)
			for _, id := range []string{"alpha", "beta", "gamma"} {
				w.Put(FleetRepo, regionPath(id), catalogueFile(t, `{"other":`+ubuntu+`,"u":`+ubuntu+`}`))
			}
			im.Git = w
			before := len(w.Commits())
			getCode, getErr := http.StatusOK, ""
			if c.errCode == "not-counted" {
				getCode, getErr = c.code, c.errCode
			}
			moved := strings.Replace(ubuntu, "img-ubuntu", "img-ubuntu-2", 1)
			for _, r := range []struct {
				method, path, body string
				code               int
				errCode            string
			}{
				{http.MethodGet, "", "", getCode, getErr},
				{http.MethodPut, "/u", moved, c.code, c.errCode},
				{http.MethodDelete, "/u", "", c.code, c.errCode},
			} {
				rec := serve(t, im, r.method, "/api/v1/sovereign/machine-images"+r.path, r.body, owner, nil)
				if rec.Code != r.code || errCode(t, rec) != r.errCode {
					t.Fatalf("%s = %d %s, want %d %q", r.method, rec.Code, rec.Body, r.code, r.errCode)
				}
			}
			want := 0
			if c.code == http.StatusAccepted {
				want = 2
			}
			if got := len(w.Commits()) - before; got != want {
				t.Errorf("commits = %d, want %d", got, want)
			}
		})
	}
}

type tokens struct{}

func (tokens) Token(context.Context, string) (string, error) { return "t", nil }

func TestRegister(t *testing.T) {
	env := func(k string) string { return map[string]string{"SOVEREIGN_FQDN": " " + fqdn + " "}[k] }
	r := chi.NewRouter()
	im := Register(r, nil, func() *k8scache.Factory { return nil }, env, func(func(string) string) (gitwrite.Config, error) {
		return gitwrite.Config{}, errors.New("no token")
	})
	if im.Git != nil || im.FQDN != fqdn {
		t.Errorf("Git = %v FQDN = %q, want nil and %q", im.Git, im.FQDN, fqdn)
	}
	if _, err := im.Machines([]string{"alpha"}); err == nil {
		t.Error("Machines without a cache counted")
	}
	var routes []string
	_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, method+" "+route)
		return nil
	})
	sort.Strings(routes)
	if strings.Join(routes, ",") != "DELETE /api/v1/sovereign/machine-images/{name},GET /api/v1/sovereign/machine-images,PUT /api/v1/sovereign/machine-images/{name}" {
		t.Errorf("routes = %v", routes)
	}
	// Each route reaches its own handler: every answer below differs from
	// what the other two handlers give for the same request.
	im.Git, im.Machines = fleet(t, `{"u":`+ubuntu+`}`), counting(nil, nil)
	for _, c := range []struct {
		method, name, body string
		code               int
	}{
		{http.MethodGet, "", "", http.StatusOK},
		{http.MethodPut, "/v", ubuntu, http.StatusAccepted},
		{http.MethodDelete, "/u", "", http.StatusAccepted},
	} {
		req := httptest.NewRequest(c.method, "/api/v1/sovereign/machine-images"+c.name, strings.NewReader(c.body))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, owner))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != c.code {
			t.Errorf("%s %s = %d %s, want %d", c.method, c.name, rec.Code, rec.Body, c.code)
		}
	}
	im = Register(chi.NewRouter(), nil, func() *k8scache.Factory { return nil }, env, func(func(string) string) (gitwrite.Config, error) {
		return gitwrite.Config{BaseURL: "http://127.0.0.1:1", Tokens: tokens{}, RobotDomain: fake.RobotDomain}, nil
	})
	if im.Git == nil {
		t.Error("Git = nil with a valid configuration")
	}
}

// TestSchemaCopy holds Schema equal to the contract file.
func TestSchemaCopy(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "..", "..", "infra", "providers", "_contract", "machine-images.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	if Schema != string(want) {
		t.Error("Schema differs from infra/providers/_contract/machine-images.schema.json; copy the file into the const")
	}
}
