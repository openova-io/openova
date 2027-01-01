package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// putOrder sends a settled order for an Organization that exists.
func (f *intakeFixture) putOrder(t *testing.T, slug, id, auth string, body map[string]any) (int, map[string]any) {
	t.Helper()
	r := chi.NewRouter()
	r.Put("/api/v1/internal/organizations/{id}/order", f.rt.HandleOrder)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/internal/organizations/"+slug+"/order?tenant="+id, bytes.NewReader(intakeJSON(t, body)))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the answer is not JSON: %q", rec.Body.String())
	}
	return rec.Code, out
}

func laterOrderBody(orderID, plan, at string) map[string]any {
	return map[string]any{
		"planSlug": plan, "orderedAt": at,
		"commerce": map[string]any{"packageSKU": "plan." + plan, "addons": []any{}, "priceSource": "offer:8", "orderID": orderID},
	}
}

// TestInternalOrgOrder_ChangesThePlanInPlace: the plan and the whole purchase
// of the Organization that exists change in one commit; a repeat, an overtaken
// order and a redelivery of the first order change nothing after it.
func TestInternalOrgOrder_ChangesThePlanInPlace(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the first order: %d %v", code, ans)
	}
	before := f.orgCommits()

	second := laterOrderBody("order-2", "l", "2026-02-01T10:00:00Z")
	if code, ans := f.putOrder(t, "zeta", "tenant-zeta", provisioningBearer, second); code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("the order for a larger plan: %d %v", code, ans)
	}
	if got := f.orgCommits() - before; got != 1 {
		t.Fatalf("%d commits for one order, want 1", got)
	}
	check := func(when string) {
		t.Helper()
		file := f.org.orgFile(t, "zeta")
		plan, _, _ := unstructured.NestedString(file.Object, "spec", "planSlug")
		commerce, _, _ := unstructured.NestedMap(file.Object, "spec", "commerce")
		want := map[string]any{"packageSKU": "plan.l", "addons": []any{}, "priceSource": "offer:8", "orderID": "order-2"}
		if plan != "l" || !reflect.DeepEqual(commerce, want) {
			t.Fatalf("%s the file has plan %q and commerce %v, want l and %v", when, plan, commerce, want)
		}
		ann := file.GetAnnotations()
		if ann[intent.OrderedAtAnnotation] != "2026-02-01T10:00:00Z" || ann[intent.AcceptedOrderAnnotation] != "order order-1" {
			t.Fatalf("%s the annotations are %v", when, ann)
		}
		if got := f.orgCommits() - before; got != 1 {
			t.Fatalf("%s %d commits, want 1", when, got)
		}
	}
	check("after the order")

	if code, ans := f.putOrder(t, "zeta", "tenant-zeta", provisioningBearer, second); code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("the order again: %d %v", code, ans)
	}
	check("after the repeat")
	if code, ans := f.putOrder(t, "zeta", "tenant-zeta", provisioningBearer, laterOrderBody("order-1b", "s", "2026-01-31T10:00:00Z")); code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("an overtaken order: %d %v", code, ans)
	}
	check("after an overtaken order")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code == http.StatusConflict {
		t.Fatalf("the first order, delivered again after the change, is refused: %d %v", code, ans)
	}
	check("after the first order came again")
	// An Organization that is launched again after the change asks with order-2;
	// an order the file never held is another one.
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-2", "l")), false); code == http.StatusConflict {
		t.Fatalf("the Organization launched again after the change is refused: %d %v", code, ans)
	}
	check("after a launch with the later order")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-9", "l")), false); code != http.StatusConflict {
		t.Fatalf("an order the file never held: %d %v, want 409", code, ans)
	}
	check("after a foreign order")
}

// TestInternalOrgOrder_Refusals: nothing is committed for a caller, an
// Organization or a purchase the route does not know.
func TestInternalOrgOrder_Refusals(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the first order: %d %v", code, ans)
	}
	before := f.orgCommits()
	good := func() map[string]any { return laterOrderBody("order-2", "l", "2026-02-01T10:00:00Z") }
	without := func(key string) map[string]any { b := good(); delete(b, key); return b }
	for name, c := range map[string]struct {
		slug, id, auth string
		body           map[string]any
		want           int
	}{
		"no identity":        {"zeta", "tenant-zeta", "", good(), http.StatusUnauthorized},
		"another id":         {"zeta", "tenant-other", provisioningBearer, good(), http.StatusConflict},
		"no such name":       {"nobody", "tenant-nobody", provisioningBearer, good(), http.StatusNotFound},
		"not a name":         {"Zeta!", "tenant-zeta", provisioningBearer, good(), http.StatusUnprocessableEntity},
		"an empty plan":      {"zeta", "tenant-zeta", provisioningBearer, laterOrderBody("order-2", " ", "2026-02-01T10:00:00Z"), http.StatusUnprocessableEntity},
		"no plan":            {"zeta", "tenant-zeta", provisioningBearer, without("planSlug"), http.StatusUnprocessableEntity},
		"no commerce":        {"zeta", "tenant-zeta", provisioningBearer, without("commerce"), http.StatusUnprocessableEntity},
		"no time":            {"zeta", "tenant-zeta", provisioningBearer, without("orderedAt"), http.StatusUnprocessableEntity},
		"a time of no shape": {"zeta", "tenant-zeta", provisioningBearer, laterOrderBody("order-2", "l", "yesterday"), http.StatusBadRequest},
	} {
		if code, ans := f.putOrder(t, c.slug, c.id, c.auth, c.body); code != c.want {
			t.Errorf("%s: %d %v, want %d", name, code, ans, c.want)
		}
	}
	if got := f.orgCommits(); got != before {
		t.Errorf("a refusal committed: %d commits, want %d", got, before)
	}
}

// TestInternalOrgOrder_APlanTheSovereignAdminAdded: a plan of the offer beyond
// the four built-in ones was paid, so it is delivered.
func TestInternalOrgOrder_APlanTheSovereignAdminAdded(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the first order: %d %v", code, ans)
	}
	if code, ans := f.putOrder(t, "zeta", "tenant-zeta", provisioningBearer, laterOrderBody("order-2", "xxl-memory", "2026-02-01T10:00:00Z")); code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("the order: %d %v", code, ans)
	}
	if plan, _, _ := unstructured.NestedString(f.org.orgFile(t, "zeta").Object, "spec", "planSlug"); plan != "xxl-memory" {
		t.Errorf("the file has plan %q", plan)
	}
}
