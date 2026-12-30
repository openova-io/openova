// Package execaccess decides how the console's direct pod shell opens: the
// WebSocket GET /api/v1/sovereigns/{id}/k8s/exec/{ns}/{pod}/{container}
// (handler.HandleK8sExecWebSocket), after the route's own tier gate.
//
//   - The cluster serves both access kinds of bp-guacamole (AccessTarget and
//     AccessGrant in the informer cache): a pod shell is an access session
//     the console opens through a grant, so the direct shell is break-glass.
//     It needs the owner tier and a reason of at least
//     clusterwrite.MinReasonLength characters in the query parameter reason,
//     and an audit event of type break-glass reaches the stream before the
//     dial (clusterwrite.BreakGlass); its result follows the dial.
//   - The cluster serves neither or only one of them: the shell opens as
//     before the access kinds, with nothing recorded.
//   - The cache cannot say which (no cache, a cluster it does not hold, a
//     cluster whose CustomResourceDefinitions it has not yet listed, or an
//     access kind the cluster defines and the cache does not hold yet):
//     503 access-state-unknown, and nothing is dialed.
//
// Every refusal is the body {"error": code, "code": status, "detail": sentence}
// of package clusterwrite.
package execaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// definitionsKind is the kind of k8scache.DefaultKinds that watches the
// CustomResourceDefinitions of a cluster.
const definitionsKind = "customresourcedefinition"

// Installed says whether the cache serves both access kinds for the cluster.
// It returns an error, never false, when the cache cannot say: there is no
// cache, or it holds no cluster of that ID. For a cluster it holds, List
// fails for a kind the cache holds no informer of. That is not yet "not
// served": AddCluster skips an access kind (Optional) whose discovery probe
// failed or found nothing, and the cache builds its informer only when the
// definitions informer of the cluster hands it the definition
// (k8scache.Factory.startOptionalOnDefinition), on the event handler's
// goroutine, after the definition is in the store. So a failed List means
// "not served" only once the definitions of the cluster are listed and none
// of them serves the kind; before that, or while one does, Installed returns
// an error. A cluster dropped between the reads has no exec
// stream either, since the stream is built from the same cache
// (cmd/api/exec_stream_wire.go).
func Installed(f *k8scache.Factory, clusterID string) (bool, error) {
	if f == nil {
		return false, errors.New("the informer cache is not started")
	}
	if !slices.Contains(f.Clusters(), clusterID) {
		return false, fmt.Errorf("the informer cache holds no cluster %q", clusterID)
	}
	for _, kind := range []string{k8scache.KindAccessTarget, k8scache.KindAccessGrant} {
		if _, _, err := f.List(clusterID, kind, nil); err == nil {
			continue
		}
		defined, err := defines(f, clusterID, kind)
		if err != nil {
			return false, err
		}
		if defined {
			return false, fmt.Errorf("cluster %q defines the kind %s and the informer cache does not hold it yet", clusterID, kind)
		}
		return false, nil
	}
	return true, nil
}

// defines says whether one CustomResourceDefinition of the cluster, as the
// cache holds them, serves the kind: its group and plural, and one entry of
// spec.versions with the kind's version and served true, the test of
// k8scache's crdServesVersion. It returns an error while the definitions
// informer of the cluster has not synced.
func defines(f *k8scache.Factory, clusterID, kind string) (bool, error) {
	if !f.Synced()[clusterID][definitionsKind] {
		return false, fmt.Errorf("the informer cache has not yet listed the resource definitions of cluster %q", clusterID)
	}
	k, ok := f.Registry().Get(kind)
	if !ok {
		return false, fmt.Errorf("the informer cache registers no kind %s", kind)
	}
	defs, _, err := f.List(clusterID, definitionsKind, nil)
	if err != nil {
		return false, fmt.Errorf("the resource definitions of cluster %q cannot be read: %w", clusterID, err)
	}
	for _, d := range defs {
		group, _, _ := unstructured.NestedString(d.Object, "spec", "group")
		plural, _, _ := unstructured.NestedString(d.Object, "spec", "names", "plural")
		if group != k.GVR.Group || plural != k.GVR.Resource {
			continue
		}
		versions, _, _ := unstructured.NestedSlice(d.Object, "spec", "versions")
		for _, v := range versions {
			m, _ := v.(map[string]any)
			if name, _ := m["name"].(string); name != k.GVR.Version {
				continue
			}
			if served, _ := m["served"].(bool); served {
				return true, nil
			}
		}
	}
	return false, nil
}

// Open applies the rules of the package to one shell request. When it returns
// false it has written the answer and the caller dials nothing. Otherwise the
// caller dials and then calls the Finish with the error of the dial.
func Open(w http.ResponseWriter, r *http.Request, f *k8scache.Factory, bus *audit.Bus, clusterID, ns, pod, container string) (clusterwrite.Finish, bool) {
	installed, err := Installed(f, clusterID)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, "access-state-unknown",
			"whether the cluster serves the access kinds cannot be read, so no shell opens: "+err.Error())
		return nil, false
	}
	if !installed {
		return func(context.Context, error) {}, true
	}
	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil || !clusterwrite.OwnerTier(claims) {
		writeJSON(w, http.StatusForbidden, "break-glass-owner-only",
			"the cluster serves the access kinds, so a pod shell opens through an access session; the direct shell is break-glass and needs the owner tier")
		return nil, false
	}
	reason := strings.TrimSpace(r.URL.Query().Get("reason"))
	if len(reason) < clusterwrite.MinReasonLength {
		writeJSON(w, http.StatusBadRequest, "break-glass-reason-required", fmt.Sprintf(
			"the direct shell is break-glass and needs a reason of at least %d characters in the query parameter reason", clusterwrite.MinReasonLength))
		return nil, false
	}
	return clusterwrite.BreakGlass(w, r, bus, clusterwrite.Write{
		Cluster: clusterID, Verb: "exec", Resource: "pods", Namespace: ns, Name: pod + "/" + container, Reason: reason,
	})
}

// writeJSON writes a refusal in the body shape of package clusterwrite.
func writeJSON(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "code": fmt.Sprint(status), "detail": detail})
}
