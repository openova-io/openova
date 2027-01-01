package routes

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

// testScopes is the resource of the TestScopes the kill route stops.
var testScopes = v1alpha1.GroupVersion.WithResource("testscopes")

// KillAnswer is the answer of a kill: the scope and the time written to it.
// RearmAfter is the scope's spec.rearmAfter when it is later than the kill, as
// read before the kill: the kill then holds only until that time.
type KillAnswer struct {
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
	RequestedAt string `json:"requestedAt"`
	RearmAfter  string `json:"rearmAfter,omitempty"`
}

// Kill stops every test run of a TestScope: it writes the time of the request
// to status.killedAt of the scope, through the status subresource, and the
// machine operations controller kills the scope's running runs (their Jobs and
// egress policies deleted) and refuses new ones until spec.rearmAfter is set
// to a time after the kill and that time has passed; a spec.rearmAfter already
// later than the kill is named in the answer. status.killedAt is the only field
// the route writes; the spec and the metadata of the scope change through Git,
// and Flux writes no status, so no reconcile takes a kill back. A time already
// recorded that is later than now is kept: a kill never moves back. The scope is
// read and written on the cluster, never from the cache, so a kill works while
// the informer is not synced. Every kill is recorded in the audit stream before
// it is made.
func (rt *Runs) Kill(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok {
		return
	}
	ns, name := chi.URLParam(r, "namespace"), chi.URLParam(r, "name")
	what := "the TestScope " + ns + "/" + name
	if len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		refuse(w, http.StatusNotFound, "scope-not-found", "no "+what)
		return
	}
	ctx := r.Context()
	scope, err := c.dyn.Resource(testScopes).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		rt.scopeRefuse(w, what, err)
		return
	}
	now := rt.now().UTC().Truncate(time.Second)
	if text, _, _ := unstructured.NestedString(scope.Object, "status", "killedAt"); text != "" {
		if killed, err := time.Parse(time.RFC3339, text); err == nil && killed.After(now) {
			now = killed.UTC()
		}
	}
	at := now.Format(time.RFC3339)
	answer := KillAnswer{Namespace: ns, Name: name, RequestedAt: at}
	if text, _, _ := unstructured.NestedString(scope.Object, "spec", "rearmAfter"); text != "" {
		if rearm, err := time.Parse(time.RFC3339, text); err == nil && rearm.After(now) {
			answer.RearmAfter = rearm.UTC().Format(time.RFC3339)
		}
	}
	patch, err := json.Marshal(map[string]any{"status": map[string]any{"killedAt": at}})
	if err != nil {
		refuse(w, http.StatusInternalServerError, "encode-failed", err.Error())
		return
	}
	finish, allowed := clusterwrite.Operation(w, r, rt.Bus, clusterwrite.Op{Cluster: c.cluster, Name: OperationMachineRun, Target: "kill testscopes " + ns + "/" + name})
	if !allowed {
		return
	}
	_, err = c.dyn.Resource(testScopes).Namespace(ns).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	finish(ctx, err)
	if err != nil {
		rt.scopeRefuse(w, what, err)
		return
	}
	writeJSON(w, http.StatusOK, answer)
}

// scopeRefuse answers a failed read or write of a scope on the cluster. A
// read that fails for another reason than a missing scope is never answered
// as a missing scope.
func (rt *Runs) scopeRefuse(w http.ResponseWriter, what string, err error) {
	switch {
	case apierrors.IsNotFound(err):
		refuse(w, http.StatusNotFound, "scope-not-found", what+": "+err.Error())
	case apierrors.IsConflict(err):
		refuse(w, http.StatusConflict, "conflict", what+" changed since it was read; send the request again")
	case apierrors.IsInvalid(err):
		refuse(w, http.StatusUnprocessableEntity, "scope-invalid", what+": "+err.Error())
	case apierrors.IsForbidden(err):
		refuse(w, http.StatusForbidden, "cluster-forbidden", what+": the cluster does not let the platform's service account do this: "+err.Error())
	default:
		if rt.Log != nil {
			rt.Log.Warn("machine run routes: the cluster refused a call", "what", what, "err", err)
		}
		refuse(w, http.StatusBadGateway, "cluster-failed", what+": "+err.Error())
	}
}
