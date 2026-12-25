package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// cardWith is a catalogue document of Blueprint name whose card depends on depends.
func cardWith(name string, depends ...interface{}) *CatalogBlueprint {
	bp := fakeBlueprintInCatalog(name, []map[string]interface{}{}, true, []string{"active-passive", "singleton"}).byKey[name+"@1.0.0"]
	if len(depends) > 0 {
		bp.Raw["spec"].(map[string]interface{})["depends"] = depends
	}
	return bp
}

// declaredOf is spec.dependsOn of Application name in acme; found is false when the field is absent.
func declaredOf(t *testing.T, dyn dynamic.Interface, name string) (entries []interface{}, found bool) {
	t.Helper()
	app, err := dyn.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Application %s: %v", name, err)
	}
	entries, found, err = unstructured.NestedSlice(app.Object, "spec", "dependsOn")
	if err != nil {
		t.Fatal(err)
	}
	return entries, found
}

func TestCreateInstance_DeclaresTheSiblingsItsCardDependsOn(t *testing.T) {
	sibling := func(name string) interface{} {
		return map[string]interface{}{"name": name, "namespace": "acme"}
	}
	bound := func(name string) interface{} {
		return map[string]interface{}{"name": name, "namespace": "acme", "context": "db/ledger"}
	}
	postgres := map[string]interface{}{"blueprint": "bp-postgres", "version": "^1"}
	mail := "bp-mail"
	for _, tc := range []struct {
		name      string
		depends   []interface{}
		installed [][2]string // Blueprint and name, in acme
		foreign   bool        // another Organization has a bp-postgres
		backing   string
		status    int
		want      []interface{}
	}{
		{name: "sibling installed", depends: []interface{}{postgres, mail},
			installed: [][2]string{{"bp-postgres", "orders"}, {"bp-blog", "blog"}}, want: []interface{}{sibling("orders")}},
		{name: "two siblings of two Blueprints, one named twice", depends: []interface{}{postgres, mail, "postgres"},
			installed: [][2]string{{"bp-postgres", "orders"}, {"bp-mail", "post"}}, want: []interface{}{sibling("orders"), sibling("post")}},
		{name: "sibling installed in the same request", depends: []interface{}{postgres},
			backing: `[{"blueprint":"bp-postgres","mode":"create"}]`, want: []interface{}{bound("ledger-postgres")}},
		{name: "sibling installed and another one created in the same request", depends: []interface{}{postgres},
			installed: [][2]string{{"bp-postgres", "orders"}},
			backing:   `[{"blueprint":"bp-postgres","mode":"create"}]`, want: []interface{}{bound("ledger-postgres")}},
		{name: "sibling missing", depends: []interface{}{postgres}},
		{name: "sibling only in another Organization", depends: []interface{}{postgres}, foreign: true},
		{name: "sibling the card does not name", installed: [][2]string{{"bp-postgres", "orders"}}},
		{name: "two instances", depends: []interface{}{postgres},
			installed: [][2]string{{"bp-postgres", "orders"}, {"bp-postgres", "stock"}}, status: http.StatusConflict},
		{name: "two instances, one chosen", depends: []interface{}{postgres},
			installed: [][2]string{{"bp-postgres", "orders"}, {"bp-postgres", "stock"}},
			backing:   `[{"blueprint":"bp-postgres","mode":"reuse","instance":"stock"}]`, want: []interface{}{bound("stock")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, dyn := newTestHandlerWithEndpoint(t, refTestBlueprint("bp-ledger"), refTestBlueprint("bp-mail"), refTestBlueprint("bp-blog"))
			h.SetCatalogClient(newFakeCatalog(cardWith("bp-ledger", tc.depends...), cardWith("bp-postgres"), cardWith("bp-mail"), cardWith("bp-blog")))
			r := newTestRouter(h)
			post := func(blueprint, name, backing string) *httptest.ResponseRecorder {
				body := `{"blueprint":"` + blueprint + `","org":"acme","name":"` + name + `","topology":"singleton"`
				if backing != "" {
					body += `,"backing":` + backing
				}
				req := httptest.NewRequest(http.MethodPost, "/catalyst/v1/apps/instances", strings.NewReader(body+"}"))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				return rec
			}
			install := func(blueprint, name, backing string) {
				t.Helper()
				if rec := post(blueprint, name, backing); rec.Code != http.StatusCreated {
					t.Fatalf("install %s: %d %s", name, rec.Code, rec.Body.String())
				}
			}
			if tc.foreign {
				if _, err := dyn.Resource(ApplicationGVR()).Namespace("other").Create(context.Background(), seedApp("uid-9", "orders", "other", "postgres"), metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			for _, i := range tc.installed {
				install(i[0], i[1], "")
			}

			if tc.status != 0 {
				rec := post("bp-ledger", "ledger", tc.backing)
				if rec.Code != tc.status {
					t.Fatalf("got %d %s, want %d", rec.Code, rec.Body.String(), tc.status)
				}
				for _, text := range []string{"dependency-ambiguous", "orders, stock", "bp-postgres"} {
					if !strings.Contains(rec.Body.String(), text) {
						t.Errorf("the refusal does not say %q: %s", text, rec.Body.String())
					}
				}
				if _, err := dyn.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "ledger", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
					t.Errorf("a refused install wrote the Application (err %v)", err)
				}
				return
			}
			install("bp-ledger", "ledger", tc.backing)
			got, found := declaredOf(t, dyn, "ledger")
			if found != (tc.want != nil) || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("spec.dependsOn = %v (present %v), want %v", got, found, tc.want)
			}

			// The same request again is the same Application, also after the
			// Organization got one more instance of the sibling. A repeated
			// reuse is refused as context-exists before any declaration.
			if strings.Contains(tc.backing, `"reuse"`) {
				return
			}
			install("bp-postgres", "later", "")
			install("bp-ledger", "ledger", tc.backing)
			if again, _ := declaredOf(t, dyn, "ledger"); !reflect.DeepEqual(again, got) {
				t.Errorf("the repeated request changed spec.dependsOn from %v to %v", got, again)
			}
		})
	}
}

// The other install route declares the same siblings and refuses the same way.
func TestHandleApplicationInstall_DeclaresTheSiblingsItsCardDependsOn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed []string
		status    int
		want      []interface{}
	}{
		{"sibling installed", []string{"orders"}, http.StatusCreated, []interface{}{map[string]interface{}{"name": "orders", "namespace": "acme"}}},
		{"sibling missing", nil, http.StatusCreated, nil},
		{"two instances", []string{"orders", "stock"}, http.StatusConflict, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewWithPDM(silentLogger(), &fakePDM{})
			factory, client := fakeApplicationDynamicFactory(refTestBlueprint("bp-postgres"))
			h.dynamicFactory = factory
			card, database := sampleWordpressBlueprint(), cardWith("bp-postgres")
			card.Raw["spec"].(map[string]interface{})["depends"] = []interface{}{map[string]interface{}{"blueprint": "bp-postgres"}}
			h.SetCatalogClient(newFakeCatalog(card, database))
			dep := installUserAccessDeployment(t, h, "dep-app-siblings")
			install := func(blueprint, version, name string, parameters map[string]interface{}) *httptest.ResponseRecorder {
				return callUserAccess(t, h, http.MethodPost, "/api/v1/sovereigns/"+dep.ID+"/applications", applicationInstallRequest{
					BlueprintRef: applicationBlueprintRef{Name: blueprint, Version: version}, Name: name,
					OrganizationRef: "acme", EnvironmentRef: "acme-prod", Parameters: parameters,
					Placement: applicationPlacement{Mode: "single-region", Regions: []string{"hz-fsn-rtz-prod"}},
				}, registerApplicationRoutes)
			}
			for _, name := range tc.installed {
				if rec := install("bp-postgres", "1.0.0", name, nil); rec.Code != http.StatusCreated {
					t.Fatalf("install %s: %d %s", name, rec.Code, rec.Body.String())
				}
			}
			rec := install("bp-wordpress", "1.2.3", "shop", map[string]interface{}{"domain": "shop.acme.com", "replicas": float64(2)})
			if rec.Code != tc.status {
				t.Fatalf("got %d %s, want %d", rec.Code, rec.Body.String(), tc.status)
			}
			if tc.status == http.StatusConflict {
				var body struct{ Error, Message string }
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error != "dependency-ambiguous" || !strings.Contains(body.Message, "the Blueprint of shop") {
					t.Fatalf("refusal %s (%v), want dependency-ambiguous of shop", rec.Body.String(), err)
				}
				return
			}
			if got, found := declaredOf(t, client, "shop"); found != (tc.want != nil) || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("spec.dependsOn = %v (present %v), want %v", got, found, tc.want)
			}
		})
	}
}
