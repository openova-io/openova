package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	yamlv3 "gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/render"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// The places where a shared card can live. A Sovereign's catalog reads the last
// four from Git; only the first is a cluster object.
const (
	sharedInCluster   = "cluster"
	sharedInSovereign = catalogSovereignOrg + "/seeded/blueprint.yaml"
	sharedInPlatform  = "openova/openova/platform/seeded/blueprint.yaml"
	sharedInProducts  = "openova/openova/products/seeded/blueprint.yaml"
	sharedInPublic    = "catalog/bp-seeded/blueprint.yaml"
	sharedNowhere     = ""
)

// unreadableGitea fails every read in one Org with something else than "not found".
type unreadableGitea struct {
	*fakeGiteaClient
	org string
}

func (u unreadableGitea) GetFile(ctx context.Context, org, repo, branch, path string) (gitea.File, error) {
	if org == u.org {
		return gitea.File{}, errors.New("gitea: 503 on " + org)
	}
	return u.fakeGiteaClient.GetFile(ctx, org, repo, branch, path)
}

func blueprintDynClientOf(t *testing.T, docs ...string) *dynamicfake.FakeDynamicClient {
	t.Helper()
	var objs []runtime.Object
	for _, doc := range docs {
		var m map[string]interface{}
		if err := yamlv3.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatal(err)
		}
		objs = append(objs, &unstructured.Unstructured{Object: m})
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		blueprintCRGVR(): "BlueprintList", blueprintCRGVRAlpha1(): "BlueprintList",
	}, objs...)
}

// privateFirstCatalog answers like catalyst-catalog for a member of acme: a card
// in the Organization's own repository comes before any shared card of its name.
func privateFirstCatalog(t *testing.T, gc *fakeGiteaClient, dyn dynamic.Interface) CatalogClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("catalyst_session"); err != nil || c.Value != testCatalogSession {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/catalog/")
		f, err := gc.GetFile(r.Context(), "acme", sharedBlueprintsRepo, blueprintBranch, name+"/blueprint.yaml")
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := f.Decoded()
		var m map[string]interface{}
		_ = yamlv3.Unmarshal(raw, &m)
		version, _ := m["spec"].(map[string]interface{})["version"].(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(CatalogBlueprint{Name: name, Version: version, Source: "org-private", Org: "acme", Raw: m})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CATALYST_CATALOG_URL", srv.URL)
	return NewChainedCatalogClient(NewCatalogClientFromEnv(), dyn)
}

// shadowFixture holds the shared card bp-seeded 1.0.0 in one place, and serves
// every route that can write a card.
type shadowFixture struct {
	gc    *fakeGiteaClient
	h     *Handler
	depID string
}

func newShadowFixture(t *testing.T, shared string) *shadowFixture {
	t.Helper()
	fx := &shadowFixture{gc: newFakeGitea(), h: NewWithPDM(silentLogger(), &fakePDM{})}
	doc := validBlueprintYAML("bp-seeded", "1.0.0")
	dyn := blueprintDynClientOf(t)
	switch shared {
	case sharedNowhere:
	case sharedInCluster:
		dyn = blueprintDynClientOf(t, doc)
	default:
		p := strings.SplitN(shared, "/", 3)
		fx.gc.files[giteaKey(p[0], p[1], "main", p[2])] = []byte(doc)
	}
	fx.h.SetOrgJWTSecret(orgBillingTestSecret)
	fx.h.SetGiteaClient(fx.gc)
	fx.h.SetCatalogClient(privateFirstCatalog(t, fx.gc, dyn))
	fx.depID = installUserAccessDeployment(t, fx.h, "dep-shadow").ID
	return fx
}

var (
	sovereignAdmin = &auth.Claims{Sub: "op-sub", Email: "admin@example.test", Tier: "owner",
		RealmAccess: auth.RealmAccess{Roles: []string{"sovereign-admin"}}}
	ownerWithoutRole = &auth.Claims{Sub: "owner-sub", Email: "owner@example.test", Tier: "owner"}
)

func (fx *shadowFixture) do(claims *auth.Claims, method, path string, body interface{}) *httptest.ResponseRecorder {
	js, _ := json.Marshal(body)
	return serveAs(claims, func(r chi.Router) {
		registerBlueprintRoutes(r, fx.h)
		r.Put("/api/v1/org/commerce/{kind}/{id}", fx.h.HandleOrgCommerceUpdate)
		r.Get("/api/v1/catalog/{name}/iac", fx.h.HandleGetCatalogBlueprintIaC)
		r.Put("/api/v1/catalog/{name}/iac", fx.h.HandleCatalogBlueprintIaCEdit)
	}, testCatalogSession, method, path, string(js))
}

func (fx *shadowFixture) publish(t *testing.T, name, version string) {
	t.Helper()
	rec := fx.do(ownerWithoutRole, http.MethodPost, "/api/v1/sovereigns/"+fx.depID+"/blueprints/publish",
		blueprintPublishRequest{Org: "acme", Name: name, Version: version, BlueprintYAML: validBlueprintYAML(name, version)})
	if rec.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", rec.Code, rec.Body.String())
	}
}

func (fx *shadowFixture) curate(claims *auth.Claims, name string) *httptest.ResponseRecorder {
	return fx.do(claims, http.MethodPost, "/api/v1/sovereigns/"+fx.depID+"/blueprints/curate",
		map[string]string{"sourceOrg": "acme", "blueprintName": name})
}

func (fx *shadowFixture) put(claims *auth.Claims, name, doc string) *httptest.ResponseRecorder {
	return fx.do(claims, http.MethodPut, "/api/v1/catalog/"+name+"/iac", map[string]string{"blueprintYaml": doc})
}

func (fx *shadowFixture) committed(name string) string {
	return string(fx.gc.files[giteaKey(catalogSovereignOrg, name, "main", "blueprint.yaml")])
}

// TestAPrivateCardNeverHidesTheSharedCard: publish a private card under the name
// of a shared one, then curate it or PUT it. The private card is not the live
// card, so the changed contract field (spec.version) is refused, wherever the
// shared card lives and whatever the caller's role is.
func TestAPrivateCardNeverHidesTheSharedCard(t *testing.T) {
	for _, shared := range []string{sharedInCluster, sharedInSovereign, sharedInPlatform, sharedInProducts, sharedInPublic} {
		for role, claims := range map[string]*auth.Claims{"sovereign-admin": sovereignAdmin, "owner without the role": ownerWithoutRole} {
			for _, route := range []string{"curate", "put"} {
				t.Run(shared+"/"+role+"/"+route, func(t *testing.T) {
					fx := newShadowFixture(t, shared)
					fx.publish(t, "bp-seeded", "9.9.9")
					var rec *httptest.ResponseRecorder
					if route == "curate" {
						rec = fx.curate(claims, "bp-seeded")
					} else {
						rec = fx.put(claims, "bp-seeded", validBlueprintYAML("bp-seeded", "9.9.9"))
					}
					if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "spec.version") {
						t.Errorf("got %d %s; want 422 naming spec.version", rec.Code, rec.Body.String())
					}
					if got := fx.committed("bp-seeded"); got != "" {
						t.Errorf("committed over the shared card:\n%s", got)
					}
				})
			}
		}
	}
}

// TestCurateRefusesAFolderThatNamesAnotherCard: curate commits the stored bytes
// as they are, so a card must name the folder it lies in, letter by letter, and
// the folder must have a valid name. The plain card of the last case is curated.
func TestCurateRefusesAFolderThatNamesAnotherCard(t *testing.T) {
	for _, tc := range []struct {
		folder, cardName, wantText string
		want                       int
	}{
		{"bp-innocent", "bp-seeded", "metadata.name", http.StatusBadRequest},
		{"bp-bp-seeded", "bp-seeded", "metadata.name", http.StatusBadRequest},
		{"bp-Not_Valid", "bp-Not_Valid", "blueprintName", http.StatusBadRequest},
		{"bp-new", "BP-New", "metadata.name", http.StatusBadRequest},
		{"bp-new", "new", "metadata.name", http.StatusBadRequest},
		{"bp-new", `"bp-new "`, "metadata.name", http.StatusBadRequest},
		{"bp-new", "bp-new", "", http.StatusOK},
	} {
		t.Run(tc.folder+"/"+tc.cardName, func(t *testing.T) {
			fx := newShadowFixture(t, sharedInPublic)
			doc := validBlueprintYAML(tc.cardName, "9.9.9")
			fx.gc.files[giteaKey("acme", sharedBlueprintsRepo, blueprintBranch, tc.folder+"/blueprint.yaml")] = []byte(doc)
			rec := fx.curate(ownerWithoutRole, tc.folder)
			if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.wantText) {
				t.Errorf("got %d %s; want %d naming %q", rec.Code, rec.Body.String(), tc.want, tc.wantText)
			}
			wantDoc := ""
			if tc.want == http.StatusOK {
				wantDoc = doc
			}
			if got := fx.committed(tc.folder); got != wantDoc {
				t.Errorf("committed %q; want %q", got, wantDoc)
			}
		})
	}
}

// TestAPrivateCardIsNotTheBaseOfAnEdit: the card edit and the IaC editor start
// from the shared card, so no later step can carry a private contract field in.
func TestAPrivateCardIsNotTheBaseOfAnEdit(t *testing.T) {
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"slug":"seeded"}`))
	}))
	defer store.Close()
	defer overrideOrgCatalog(store.URL)()

	for _, shared := range []string{sharedInCluster, sharedInPublic} {
		t.Run(shared, func(t *testing.T) {
			fx := newShadowFixture(t, shared)
			fx.publish(t, "bp-seeded", "9.9.9")

			rec := fx.do(ownerWithoutRole, http.MethodGet, "/api/v1/catalog/bp-seeded/iac", nil)
			if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "1.0.0") || strings.Contains(body, "9.9.9") {
				t.Errorf("the editor opened %d %s; want the shared card 1.0.0", rec.Code, body)
			}
			rec = fx.do(sovereignAdmin, http.MethodPut, "/api/v1/org/commerce/apps/seeded", map[string]string{"slug": "seeded", "name": "Seeded (edited)"})
			got := fx.committed("bp-seeded")
			if rec.Code != http.StatusOK || !strings.Contains(got, "Seeded (edited)") || !strings.Contains(got, "1.0.0") || strings.Contains(got, "9.9.9") {
				t.Fatalf("card edit: %d %s\n%s", rec.Code, rec.Body.String(), got)
			}
			// The committed card is the live card of every later write.
			if rec := fx.put(ownerWithoutRole, "bp-seeded", validBlueprintYAML("bp-seeded", "9.9.9")); rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("PUT after the card edit: %d %s", rec.Code, rec.Body.String())
			}
			if rec := fx.curate(sovereignAdmin, "bp-seeded"); rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("curate after the card edit: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestAStaleCommittedCardTakesItsVersionFromTheSharedCard: a committed file that
// lost spec.version is refilled, and never from the caller's private card.
func TestAStaleCommittedCardTakesItsVersionFromTheSharedCard(t *testing.T) {
	fx := newShadowFixture(t, sharedInCluster)
	fx.gc.files[giteaKey(catalogSovereignOrg, "bp-seeded", "main", "blueprint.yaml")] =
		[]byte(strings.Replace(validBlueprintYAML("bp-seeded", "1.0.0"), "  version: 1.0.0\n", "", 1))
	fx.publish(t, "bp-seeded", "9.9.9")
	if rec := fx.put(ownerWithoutRole, "bp-seeded", validBlueprintYAML("bp-seeded", "9.9.9")); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("the private version: %d %s; want 422", rec.Code, rec.Body.String())
	}
	if rec := fx.put(ownerWithoutRole, "bp-seeded", validBlueprintYAML("bp-seeded", "1.0.0")); rec.Code != http.StatusOK {
		t.Errorf("the shared version: %d %s; want 200", rec.Code, rec.Body.String())
	}
}

// TestCurate_ACardThatIsOnlyPrivateIsNew: the private copy is the source of the
// curation, not a live card; a place that cannot be read is not "absent".
func TestCurate_ACardThatIsOnlyPrivateIsNew(t *testing.T) {
	t.Run("no shared card", func(t *testing.T) {
		fx := newShadowFixture(t, sharedNowhere)
		fx.publish(t, "bp-new", "0.1.0")
		if rec := fx.curate(sovereignAdmin, "bp-new"); rec.Code != http.StatusOK || fx.committed("bp-new") == "" {
			t.Fatalf("got %d %s; want 200 and the card committed", rec.Code, rec.Body.String())
		}
	})
	for _, org := range []string{"openova", "catalog"} {
		t.Run("Git fails on "+org, func(t *testing.T) {
			fx := newShadowFixture(t, sharedNowhere)
			fx.publish(t, "bp-new", "0.1.0")
			fx.h.SetGiteaClient(unreadableGitea{fx.gc, org})
			if rec := fx.curate(sovereignAdmin, "bp-new"); rec.Code != http.StatusBadGateway || fx.committed("bp-new") != "" {
				t.Fatalf("got %d %s; want 502 and nothing committed", rec.Code, rec.Body.String())
			}
		})
	}
	t.Run("the cluster fails", func(t *testing.T) {
		fx := newShadowFixture(t, sharedNowhere)
		fx.publish(t, "bp-new", "0.1.0")
		dyn := blueprintDynClientOf(t)
		dyn.PrependReactor("get", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("the API server is away")
		})
		fx.h.SetCatalogClient(privateFirstCatalog(t, fx.gc, dyn))
		if rec := fx.curate(sovereignAdmin, "bp-new"); rec.Code != http.StatusBadGateway || fx.committed("bp-new") != "" {
			t.Fatalf("got %d %s; want 502 and nothing committed", rec.Code, rec.Body.String())
		}
	})
}

// TestCatalogWrite_RefusesASourceKindTheClusterRefuses: the Blueprint CRD's enum
// is checked before the commit, so a card Flux cannot apply gets no 200.
func TestCatalogWrite_RefusesASourceKindTheClusterRefuses(t *testing.T) {
	for _, kind := range []string{"HelmRepository", "OCIRepository", `""`, "7"} {
		doc := strings.Replace(validBlueprintYAML("bp-new", "0.1.0"), "kind: HelmChart", "kind: "+kind, 1)
		for _, route := range []string{"curate", "put"} {
			t.Run(kind+"/"+route, func(t *testing.T) {
				fx := newShadowFixture(t, sharedNowhere)
				fx.gc.files[giteaKey("acme", sharedBlueprintsRepo, blueprintBranch, "bp-new/blueprint.yaml")] = []byte(doc)
				var rec *httptest.ResponseRecorder
				if route == "curate" {
					rec = fx.curate(sovereignAdmin, "bp-new")
				} else {
					rec = fx.put(sovereignAdmin, "bp-new", doc)
				}
				if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "spec.manifests.source.kind") {
					t.Fatalf("got %d %s; want 422 naming the field", rec.Code, rec.Body.String())
				}
				for _, allowed := range []string{render.SourceKindHelmChart, render.SourceKindKustomize, render.SourceKindOAM} {
					if !strings.Contains(rec.Body.String(), allowed) {
						t.Errorf("the answer does not name %s: %s", allowed, rec.Body.String())
					}
				}
				if fx.committed("bp-new") != "" {
					t.Error("the refused card was committed")
				}
			})
		}
	}
}

// TestCatalogWrite_RefusesACardTwoReadersReadDifferently: the catalog service
// decodes the committed bytes with another YAML library than the check, so every
// route refuses a document that the two can read as two cards.
func TestCatalogWrite_RefusesACardTwoReadersReadDifferently(t *testing.T) {
	card := validBlueprintYAML("bp-new", "0.1.0")
	with := func(old, repl string) string { return strings.Replace(card, old, repl, 1) }
	for name, tc := range map[string]struct{ doc, want string }{
		"merge key in metadata": {with("metadata:\n", "metadata:\n  <<: {name: bp-seeded}\n"), "merge key"},
		"merge key in spec":     {with("spec:\n", "spec:\n  <<: {version: 9.9.9}\n"), "merge key"},
		"anchor and alias":      {with("title: Test Blueprint", "title: &t Test\n    summary: *t"), "anchor or alias"},
		"repeated key":          {with("  name: bp-new\n", "  name: bp-seeded\n  name: bp-new\n"), "already defined"},
		"second document":       {card + "---\n" + validBlueprintYAML("bp-seeded", "9.9.9"), "more than one YAML document"},
		"byte-order mark":       {"\uFEFF" + card, "byte-order mark"},
		"old boolean":           {with("title: Test Blueprint", "title: yes"), ".spec.card.title"},
	} {
		for _, route := range []string{"publish", "curate", "put"} {
			t.Run(name+"/"+route, func(t *testing.T) {
				fx := newShadowFixture(t, sharedNowhere)
				if route == "curate" {
					fx.gc.files[giteaKey("acme", sharedBlueprintsRepo, blueprintBranch, "bp-new/blueprint.yaml")] = []byte(tc.doc)
				}
				before := len(fx.gc.files)
				var rec *httptest.ResponseRecorder
				switch route {
				case "publish":
					rec = fx.do(ownerWithoutRole, http.MethodPost, "/api/v1/sovereigns/"+fx.depID+"/blueprints/publish",
						blueprintPublishRequest{Org: "acme", Name: "bp-new", Version: "0.1.0", BlueprintYAML: tc.doc})
				case "curate":
					rec = fx.curate(sovereignAdmin, "bp-new")
				case "put":
					rec = fx.put(sovereignAdmin, "bp-new", tc.doc)
				}
				if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
					t.Errorf("got %d %s; want 400 naming %q", rec.Code, rec.Body.String(), tc.want)
				}
				if len(fx.gc.files) != before {
					t.Error("the refused card was committed")
				}
			})
		}
	}
}
