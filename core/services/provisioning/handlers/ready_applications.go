package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

// readyApplicationsPath is the internal route the organizations service asks
// before it closes an Organization whose order is paid back (BSS-629). A setup is
// called failed when one Application takes over ten minutes; that says nothing
// about what runs by now. Below /provisioning/internal/, so the gateway answers
// 404 to it from outside.
const readyApplicationsPath = "GET /provisioning/internal/organizations/{slug}/ready-applications"

// InternalAudience is the audience the caller's projected token carries and the
// TokenReview asks for. The chart gives the organizations service's Pod one.
const InternalAudience = "provisioning-internal"

// InternalCaller is the one account the internal route admits: the organizations
// service.
const InternalCaller = "system:serviceaccount:org-services:organizations"

// internalOnly admits InternalCaller only: 401 without a token the review
// accepts, 403 for another account, 502 when the review could not be made.
func (h *Handler) internalOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		token = strings.TrimSpace(token)
		if !isBearer || token == "" || h.InternalReviewer == nil {
			respond.Error(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		user, err := h.InternalReviewer.Review(r.Context(), token)
		switch {
		case errors.Is(err, tokenreview.ErrTokenRejected):
			respond.Error(w, http.StatusUnauthorized, "unauthenticated")
		case err != nil:
			slog.Error("internal route: token review failed", "path", r.URL.Path, "error", err)
			respond.Error(w, http.StatusBadGateway, "token-review-failed")
		case user != InternalCaller:
			slog.Warn("internal route: refused another account", "path", r.URL.Path, "account", user)
			respond.Error(w, http.StatusForbidden, "forbidden")
		default:
			next(w, r)
		}
	}
}

// InternalReadyApplications names what of the Organization {slug} its customer
// can use at this moment, read from the cluster at every call:
//
//	200 {"slug":"acme","applications":["wordpress-tenant-a"]}
//
// An empty list = nothing is ready. A cluster that cannot be read is 503, never
// an empty list: the caller deletes on the answer.
func (h *Handler) InternalReadyApplications(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if !validTenantSlug(slug) {
		respond.Error(w, http.StatusBadRequest, "not the name of an Organization")
		return
	}
	read := h.k8sGet
	if h.ReadCluster != nil {
		read = h.ReadCluster
	}
	body, err := read("/api/v1/namespaces/" + slug + "/pods")
	var ready []string
	if err == nil {
		ready, err = readyApplications(body)
	}
	if err != nil {
		slog.Error("the Applications of an Organization cannot be read", "slug", slug, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, "the Applications cannot be read")
		return
	}
	respond.OK(w, map[string]any{"slug": slug, "applications": ready})
}

// orgPod is what readyApplications reads of a pod.
type orgPod struct {
	Metadata struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		PriorityClassName string `json:"priorityClassName"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
}

// readyApplications names the Applications of a namespace's pod list that have a
// ready pod, each once, sorted, never nil.
func readyApplications(body []byte) ([]string, error) {
	var list struct {
		Kind  string   `json:"kind"`
		Items []orgPod `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("read the pod list: %w", err)
	}
	if list.Kind != "PodList" {
		return nil, fmt.Errorf("read the pod list: the answer is a %q", list.Kind)
	}
	ready := []string{}
	for _, p := range list.Items {
		if name := usableApplication(p); name != "" {
			ready = append(ready, name)
		}
	}
	slices.Sort(ready)
	return slices.Compact(ready), nil
}

// orgPlatformPriorityClass is stamped on every pod of an Organization's own
// platform (core/controllers/organization/internal/gitops/platform_scope.go,
// OrgPlatformPriorityClassName).
const orgPlatformPriorityClass = "catalyst-org-platform"

// usableApplication names the Application of a ready pod that serves the
// customer, "" for every other pod. What it does not know it names: a pod too
// many keeps an Organization that could have been closed, a pod too few deletes
// one that is used.
func usableApplication(p orgPod) string {
	labels := p.Metadata.Labels
	if p.Status.Phase != "Running" {
		return ""
	}
	if !slices.ContainsFunc(p.Status.Conditions, func(c struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	}) bool {
		return c.Type == "Ready" && c.Status == "True"
	}) {
		return ""
	}
	inner, synced := vclusterInnerPodName(p.Metadata.Name)
	if synced || labels[vclusterManagedByLabel] != "" {
		if labels["vcluster.loft.sh/namespace"] == "kube-system" {
			return "" // the DNS every vCluster brings
		}
		if inner == "" {
			inner = p.Metadata.Name
		}
		return inner
	}
	// A database, a job and the webmail page are parts of an Application that
	// nobody can use alone.
	if labels["cnpg.io/cluster"] != "" || labels["job-name"] != "" || labels["batch.kubernetes.io/job-name"] != "" ||
		labels["catalyst.openova.io/component"] == "webmail" {
		return ""
	}
	instance := labels["app.kubernetes.io/instance"]
	for product := range applicationOfProduct {
		if applicationWorkloadPod(labels, product) {
			return instance
		}
	}
	// The platform every Organization gets. The labels beside the class are for
	// the pods that are older than the stamp.
	if p.Spec.PriorityClassName == orgPlatformPriorityClass || labels["app"] == "vcluster" ||
		instance == "bp-keycloak" || instance == "bp-agenity" || labels["app.kubernetes.io/name"] == "bp-oidc-gate" {
		return ""
	}
	if instance != "" {
		return instance
	}
	return p.Metadata.Name
}
