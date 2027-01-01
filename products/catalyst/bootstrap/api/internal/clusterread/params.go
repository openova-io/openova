package clusterread

import (
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/httpanswer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// Params extracts the canonical (clusterID, kind, ns, name)
// tuple from a chi-routed request. Returns (..., false) when any
// required path-param is missing — caller should early-return.
//
// The returned `kind` string is the CANONICAL singular Kind.Name
// (resolved through k8scache.Registry.Get → byName/byPlural/short
// alias), NOT the raw URL segment. This is what every downstream
// helper (isScalableKind, isRestartableKind, ResourceClient,
// flux-managed gating) MUST receive — the matrix and `kubectl` muscle
// memory both surface plurals (`/k8s/deployments/...`,
// `/k8s/configmaps/...`) and the helpers were silently rejecting
// every plural URL with `kind-not-restartable`/`kind-not-scalable`
// before this canonicalisation step landed (qa-loop iter-7 TC-215,
// TC-218, TC-243 root cause).
func (a *API) Params(w http.ResponseWriter, r *http.Request) (string, string, string, string, bool) {
	clusterID := chi.URLParam(r, "id")
	rawKind := chi.URLParam(r, "kind")
	ns := chi.URLParam(r, "ns")
	name := chi.URLParam(r, "name")
	if clusterID == "" || rawKind == "" || name == "" {
		http.Error(w, "missing path parameters", http.StatusBadRequest)
		return "", "", "", "", false
	}
	if ns == "_" {
		ns = ""
	}
	clusterID = a.Resolve(clusterID)
	kind, ok := a.Cache.Registry().Get(rawKind)
	if !ok {
		httpanswer.JSON(w, http.StatusNotFound, map[string]any{
			"error":          "unknown-kind",
			"kind":           rawKind,
			"availableKinds": a.Cache.Registry().Names(),
		})
		return "", "", "", "", false
	}
	return clusterID, kind.Name, ns, name, true
}

// ResourceClient returns the (dynamic.Interface, k8scache.Kind)
// tuple for the given kind on the given cluster. Wraps DynamicClientFor
// + Registry lookup so callers don't repeat the boilerplate. The kind
// is guaranteed-found because Params already validated it.
func (a *API) ResourceClient(clusterID, kindName string) (dynamic.Interface, k8scache.Kind, error) {
	dyn, err := a.Cache.DynamicClientFor(clusterID)
	if err != nil {
		return nil, k8scache.Kind{}, err
	}
	kind, ok := a.Cache.Registry().Get(kindName)
	if !ok {
		return nil, k8scache.Kind{}, fmt.Errorf("kind %q not registered", kindName)
	}
	return dyn, kind, nil
}
