package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

func rgKitPath(region string) string {
	return "clusters/" + kkFQDN + "/regions/" + region + "/" + KitFile
}

// rgKitSeed is the kit's Kustomization as seed-repo commits it, with one patch
// that is not a ring's, the ring patch of access in the form of one patch per
// ring written before SOV-153 (a switch replaces it with the one set-based
// patch), and a patch on the label of operations that is not a delete patch,
// so not a ring's either.
const rgKitSeed = "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  annotations:\n" +
	"    catalyst.openova.io/change-id: seed\n  name: bootstrap-kit\n  namespace: flux-system\nspec:\n" +
	"  patches:\n  - patch: keep-me\n    target:\n      kind: HelmRelease\n      name: bp-x\n" +
	"  - patch: |\n      $patch: delete\n      apiVersion: helm.toolkit.fluxcd.io/v2\n      kind: HelmRelease\n" +
	"      metadata:\n        name: any\n    target:\n      kind: HelmRelease\n      labelSelector: catalyst.openova.io/ring=access\n" +
	"  - patch: keep-me-too\n    target:\n      kind: HelmRelease\n      labelSelector: catalyst.openova.io/ring=operations\n" +
	"  path: ./clusters/_template/bootstrap-kit\n  prune: true\n"

// rgKeptByRing is the patch of rgKitSeed on the label of operations, as rgKit
// lists it: no ring switch removes it.
const rgKeptByRing = "catalyst.openova.io/ring=operations (not a delete patch)"

// rgWriter seeds the variables documents and the kit files of alpha and beta.
func rgWriter(t *testing.T) *fake.Writer {
	w := kkWriter(t)
	w.Put(FleetRepo, rgKitPath("alpha"), []byte(rgKitSeed))
	w.Put(FleetRepo, rgKitPath("beta"), []byte(rgKitSeed))
	return w
}

func rgPut(t *testing.T, g gitwrite.Writer, claims *auth.Claims, body string) *httptest.ResponseRecorder {
	t.Helper()
	route := &RingsRoute{Git: g, FQDN: kkFQDN}
	router := chi.NewRouter()
	router.Put("/api/v1/sovereign/rings", route.Put)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/sovereign/rings", strings.NewReader(body))
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// rgKit reads the patch targets and the change-id annotation of one region's
// kit file.
func rgKit(t *testing.T, w *fake.Writer, region string) ([]string, string) {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, rgKitPath(region))
	if err != nil {
		t.Fatalf("read %s: %v", region, err)
	}
	var doc struct {
		Metadata struct{ Annotations map[string]string } `json:"metadata"`
		Spec     struct {
			Patches []struct {
				Patch  string            `json:"patch"`
				Target map[string]string `json:"target"`
			} `json:"patches"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("parse %s: %v", region, err)
	}
	var targets []string
	for _, p := range doc.Spec.Patches {
		target := p.Target["name"] + p.Target["labelSelector"]
		if p.Target["labelSelector"] != "" && !strings.HasPrefix(p.Patch, "$patch: delete\n") {
			target += " (not a delete patch)"
		}
		targets = append(targets, target)
	}
	return targets, doc.Metadata.Annotations["catalyst.openova.io/change-id"]
}

// TestRingsCommitKeyAndKitInOneCommit: one commit changes, in every region,
// the key RINGS_DISABLED_JSON and the kit's delete patches; the patch that is
// not a ring's stays and the ring no longer listed loses its patch.
func TestRingsCommitKeyAndKitInOneCommit(t *testing.T) {
	w := rgWriter(t)
	rec := rgPut(t, w, kkOwner, `{"disabled":["commerce","ai"]}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	commits := w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits, want 1", len(commits))
	}
	c := commits[0]
	if want := []string{kkPath("alpha"), rgKitPath("alpha"), kkPath("beta"), rgKitPath("beta")}; !reflect.DeepEqual(c.Paths, want) {
		t.Fatalf("commit paths %v, want %v", c.Paths, want)
	}
	if c.Author.Email != "owner@example.test" || !strings.HasPrefix(c.Message, "rings: set the rings switched off\n") {
		t.Fatalf("author %v, message %q", c.Author, c.Message)
	}
	var resp struct {
		Commit   string   `json:"commit"`
		Paths    []string `json:"paths"`
		Disabled []string `json:"disabled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Commit != c.SHA || !reflect.DeepEqual(resp.Paths, c.Paths) ||
		!reflect.DeepEqual(resp.Disabled, []string{"ai", "commerce"}) {
		t.Fatalf("response %s (%v)", rec.Body, err)
	}
	for _, region := range []string{"alpha", "beta"} {
		data, changeID := kkData(t, w, region)
		if data["RINGS_DISABLED_JSON"] != `["ai","commerce"]` || data["MODEL_X"] != "false" || !strings.Contains(c.Message, "\nChange-Id: "+changeID+"\n") {
			t.Fatalf("%s data %v change-id %q", region, data, changeID)
		}
		targets, kitChange := rgKit(t, w, region)
		if want := []string{"bp-x", "catalyst.openova.io/ring in (ai,commerce)", rgKeptByRing}; !reflect.DeepEqual(targets, want) || kitChange != changeID {
			t.Fatalf("%s kit patches %q change-id %q, want %q and %q", region, targets, kitChange, want, changeID)
		}
	}
	if rec := rgPut(t, w, kkOwner, `{"disabled":["ai","commerce"]}`); rec.Code != http.StatusAccepted || len(w.Commits()) != 1 {
		t.Fatalf("the same list again: status %d, %d commits; want 202 and no new commit", rec.Code, len(w.Commits()))
	}
	if rec := rgPut(t, w, kkOwner, `{"disabled":[]}`); rec.Code != http.StatusAccepted || len(w.Commits()) != 2 {
		t.Fatalf("every ring on: status %d, %d commits", rec.Code, len(w.Commits()))
	}
	if data, _ := kkData(t, w, "beta"); data["RINGS_DISABLED_JSON"] != "[]" {
		t.Fatalf("every ring on: RINGS_DISABLED_JSON %q", data["RINGS_DISABLED_JSON"])
	}
	if targets, _ := rgKit(t, w, "beta"); !reflect.DeepEqual(targets, []string{"bp-x", rgKeptByRing}) {
		t.Fatalf("every ring on: kit patches %q", targets)
	}
}

func TestRingsRefusals(t *testing.T) {
	admin := &auth.Claims{Email: "admin@example.test", Tier: "admin"}
	cases := []struct {
		name, body     string
		claims         *auth.Claims
		code           int
		errCode, field string
	}{
		{"no session", `{"disabled":["ai"]}`, nil, 403, "forbidden", ""},
		{"tier admin", `{"disabled":["ai"]}`, admin, 403, "forbidden", ""},
		{"no list", `{}`, kkOwner, 400, "bad-rings", "disabled"},
		{"required ring", `{"disabled":["foundation"]}`, kkOwner, 400, "bad-rings", "disabled"},
		{"unknown ring", `{"disabled":["web"]}`, kkOwner, 400, "bad-rings", "disabled"},
		{"ring twice", `{"disabled":["ai","ai"]}`, kkOwner, 400, "bad-rings", "disabled"},
		{"unknown field", `{"disabled":["ai"],"regions":["alpha"]}`, kkOwner, 400, "bad-body", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := rgWriter(t)
			rec := rgPut(t, w, tc.claims, tc.body)
			var got map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != tc.code || got["error"] != tc.errCode || got["field"] != tc.field || len(w.Commits()) != 0 {
				t.Fatalf("status %d body %s, %d commits; want %d error %q field %q and no commit", rec.Code, rec.Body, len(w.Commits()), tc.code, tc.errCode, tc.field)
			}
		})
	}
}

// TestRingsRegionNotSeeded: a region whose kit file is missing refuses the
// whole change; no region is committed.
func TestRingsRegionNotSeeded(t *testing.T) {
	w := kkWriter(t)
	w.Put(FleetRepo, rgKitPath("alpha"), []byte(rgKitSeed))
	rec := rgPut(t, w, kkOwner, `{"disabled":["ai"]}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"region-not-seeded"`) || len(w.Commits()) != 0 {
		t.Fatalf("status %d body %s, %d commits; want 409 region-not-seeded and no commit", rec.Code, rec.Body, len(w.Commits()))
	}
	for _, bad := range []struct{ from, to string }{
		{"name: bootstrap-kit", "name: sovereign-tls"},
		{"apiVersion: kustomize.toolkit.fluxcd.io/v1", "apiVersion: kustomize.config.k8s.io/v1beta1"},
	} {
		w.Put(FleetRepo, rgKitPath("beta"), []byte(strings.Replace(rgKitSeed, bad.from, bad.to, 1)))
		if rec := rgPut(t, w, kkOwner, `{"disabled":["ai"]}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"bad-document"`) || len(w.Commits()) != 0 {
			t.Fatalf("%s: status %d body %s; want 409 bad-document and no commit", bad.to, rec.Code, rec.Body)
		}
	}
}

func TestRingsGitUnreachable(t *testing.T) {
	for name, g := range map[string]gitwrite.Writer{"not configured": nil, "unreachable": downWriter{}} {
		if rec := rgPut(t, g, kkOwner, `{"disabled":["ai"]}`); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status %d body %s, want 503", name, rec.Code, rec.Body)
		}
	}
}
