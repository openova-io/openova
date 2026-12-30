package handler

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/productdoor"
)

type doorRecords struct{}

func (doorRecords) Publish(context.Context, audit.Event) error { return nil }

// TestProductDoorOrdersAnItem: an order through the products' door is an
// Application of the product's Organization, made by the real create route
// with the claims that the door gives.
func TestProductDoorOrdersAnItem(t *testing.T) {
	h, dyn := newTestHandlerWithEndpoint(t)
	h.SetCatalogClient(fakeBlueprintInCatalog("bp-postgres", []map[string]interface{}{}, true, []string{"singleton"}))
	clients := func() (kubernetes.Interface, error) {
		cs := fakek8s.NewSimpleClientset()
		cs.PrependReactor("create", "tokenreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
			tr := a.(clienttesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
			tr.Status = authnv1.TokenReviewStatus{Authenticated: true, Audiences: tr.Spec.Audiences, User: authnv1.UserInfo{Username: productdoor.Account}}
			return true, tr, nil
		})
		return cs, nil
	}
	rights := func(string) string {
		return `{"products":[{"name":"shop","organization":"acme","environment":"acme-prod"}]}`
	}
	door := productdoor.New(slog.New(slog.NewTextHandler(io.Discard, nil)), clients, rights,
		audit.NewBus(audit.BusConfig{Publisher: doorRecords{}}), nil, h.HandleCreateInstance)
	r := chi.NewRouter()
	r.Post("/{org}/{product}", door.HandleItem)

	order := func(name string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/acme/shop", strings.NewReader(
			`{"blueprint":"bp-postgres","name":"`+name+`","values":{"instance":{"name":"`+name+`","namespace":"acme"}}}`))
		req.Header.Set("Authorization", "Bearer t")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	if w := order("shop-db"); w.Code != http.StatusCreated {
		t.Fatalf("order of the product's item = %d %s, want 201", w.Code, w.Body)
	}
	if _, err := dyn.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "shop-db", metav1.GetOptions{}); err != nil {
		t.Errorf("the ordered Application: %v", err)
	}
	if w := order("maps-db"); w.Code != http.StatusForbidden {
		t.Errorf("order of another product's item = %d %s, want 403", w.Code, w.Body)
	}
	if _, err := dyn.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "maps-db", metav1.GetOptions{}); err == nil {
		t.Error("another product's item was made")
	}
}
