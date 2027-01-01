package main

// SEC-620: the internal routes admit only billing's service-account token.
// SEC-629: a call without one passes only while billing of the release before
// still runs. Each case goes through this service's real routes(), its real
// wiring and the shared tokenreview package; only the API server is a fake.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/core/services/shared/tokenreview"
	"github.com/openova-io/openova/core/services/tenant/handlers"
)

const billingAccount = "system:serviceaccount:org-services:billing"

// billingPod is a Pod of the billing Deployment as the API server lists it.
func billingPod(phase string, terminating bool, volumes ...string) map[string]any {
	named := make([]map[string]any, 0, len(volumes))
	for _, v := range volumes {
		named = append(named, map[string]any{"name": v})
	}
	meta := map[string]any{"name": "billing", "labels": map[string]any{"app": "org-billing"}}
	if terminating {
		meta["deletionTimestamp"] = "2030-01-02T03:04:05Z"
	}
	return map[string]any{"metadata": meta, "spec": map[string]any{"volumes": named}, "status": map[string]any{"phase": phase}}
}

// toFake sends every request to the fake API server, whatever host it names.
type toFake struct{ host string }

func (f toFake) RoundTrip(r *http.Request) (*http.Response, error) {
	out := r.Clone(r.Context())
	out.URL.Scheme, out.URL.Host = "http", f.host
	return http.DefaultTransport.RoundTrip(out)
}

// listPods answers the list of Pods as the API server does: only to the pod's
// own token, only the billing Pods of org-services when these are asked for,
// and without the finished ones when the field selector says so. No pods at
// all (nil) stands for a list that cannot be read.
func listPods(t *testing.T, w http.ResponseWriter, r *http.Request, pods []map[string]any) {
	q := r.URL.Query()
	if r.Method != http.MethodGet || r.URL.Path != "/api/v1/namespaces/org-services/pods" ||
		q.Get("labelSelector") != "app=org-billing" || r.Header.Get("Authorization") != "Bearer pod" {
		t.Errorf("unexpected call of the API server: %s %s", r.Method, r.URL)
	}
	if pods == nil {
		http.Error(w, "etcd is away", http.StatusInternalServerError)
		return
	}
	items := []map[string]any{}
	for _, p := range pods {
		phase := p["status"].(map[string]any)["phase"].(string)
		if !slices.Contains(strings.Split(q.Get("fieldSelector"), ","), "status.phase!="+phase) {
			items = append(items, p)
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"kind": "PodList", "apiVersion": "v1", "items": items})
}

// fakeAPIServer answers TokenReviews the way the API server does: a token is
// authenticated only for an audience it was issued for. pods gives the billing
// Pods that exist at the moment of a call.
func fakeAPIServer(t *testing.T, pods func() []map[string]any) *tokenreview.KubeTokenReviewer {
	t.Helper()
	tokens := map[string]struct{ user, audience string }{
		"billing":        {billingAccount, "organizations-internal"},
		"billing-wallet": {billingAccount, "billing-wallet"},
		"gateway":        {"system:serviceaccount:org-services:gateway", "organizations-internal"},
		"other-ns":       {"system:serviceaccount:acme:billing", "organizations-internal"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
			listPods(t, w, r, pods())
			return
		}
		var in struct {
			Spec struct {
				Token     string   `json:"token"`
				Audiences []string `json:"audiences"`
			} `json:"spec"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Errorf("review body: %v", err)
		}
		if in.Spec.Token == "review-fails" {
			http.Error(w, "etcd is away", http.StatusInternalServerError)
			return
		}
		status := map[string]any{"authenticated": false}
		if tok, ok := tokens[in.Spec.Token]; ok && slices.Contains(in.Spec.Audiences, tok.audience) {
			status = map[string]any{
				"authenticated": true,
				"user":          map[string]any{"username": tok.user},
				"audiences":     []string{tok.audience},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"apiVersion": "authentication.k8s.io/v1", "kind": "TokenReview", "status": status,
		})
	}))
	t.Cleanup(srv.Close)
	podToken := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(podToken, []byte("pod"), 0o600); err != nil {
		t.Fatal(err)
	}
	host, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &tokenreview.KubeTokenReviewer{
		URL: tokenreview.DefaultReviewURL, TokenFile: podToken, Audience: handlers.InternalAudience,
		Client: &http.Client{Transport: toFake{host.Host}},
	}
}

func TestInternalRoutes_AdmitOnlyBilling(t *testing.T) {
	older := billingPod("Running", false, "kube-api-access")
	olderEnding := billingPod("Running", true, "kube-api-access")
	olderEvicted := billingPod("Failed", false, "kube-api-access")
	newer := billingPod("Running", false, "kube-api-access", "organizations-token")
	newerStarting := billingPod("Pending", false, "kube-api-access", "organizations-token")
	type pods = []map[string]any
	rolledOut, rolling, unreadable := pods{newer}, pods{older, newerStarting}, pods(nil)
	routesUnderTest := []struct{ method, path string }{
		{http.MethodGet, "/tenant/internal/tenants/t1/subdomain"},
		{http.MethodGet, "/tenant/internal/tenants/t1/app-configs"},
		{http.MethodPost, "/tenant/internal/tenants/t1/launch"},
		{http.MethodPost, "/tenant/internal/tenants/t1/close-unlaunched"},
		{http.MethodGet, "/tenant/internal/tenants/t1/close-unlaunched"},
		{http.MethodPost, "/tenant/internal/tenants/t1/orders/o1/withdraw"},
		{http.MethodGet, "/tenant/internal/tenants/t1/orders/o1/withdraw"},
		{http.MethodGet, "/internal/users/u1/organizations"},
	}
	// 500: the call reached the handler, which has no store here, and
	// Recovery answers its panic.
	const reached = http.StatusInternalServerError
	cases := []struct {
		name          string
		billing       pods
		authorization string
		want          int
	}{
		{"billing's token", rolledOut, "Bearer billing", reached},
		{"no token", rolledOut, "", http.StatusUnauthorized},
		{"not a bearer", rolledOut, "Basic billing", http.StatusUnauthorized},
		{"unknown token", rolledOut, "Bearer forged", http.StatusUnauthorized},
		{"billing's token of another audience", rolledOut, "Bearer billing-wallet", http.StatusUnauthorized},
		{"another service account", rolledOut, "Bearer gateway", http.StatusForbidden},
		{"an account billing of another namespace", rolledOut, "Bearer other-ns", http.StatusForbidden},
		{"the review cannot be made", rolledOut, "Bearer review-fails", http.StatusBadGateway},
		{"upgrade, the rollout still runs: no token", rolling, "", reached},
		{"upgrade, the older Pod still ends: no token", pods{olderEnding, newer}, "", reached},
		{"upgrade: another service account", rolling, "Bearer gateway", http.StatusForbidden},
		{"upgrade: another audience", rolling, "Bearer billing-wallet", http.StatusUnauthorized},
		{"upgrade: not a bearer", rolling, "Basic billing", http.StatusUnauthorized},
		{"upgrade finished, an evicted older Pod is left: no token", pods{olderEvicted, newer}, "", http.StatusUnauthorized},
		{"a later upgrade, both releases send the token: no token", pods{newer, newerStarting}, "", http.StatusUnauthorized},
		{"a fresh install, billing not there yet: no token", pods{}, "", http.StatusUnauthorized},
		{"the billing Pods cannot be read: no token", unreadable, "", http.StatusBadGateway},
		{"the billing Pods cannot be read: billing's token", unreadable, "Bearer billing", reached},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ready atomic.Bool
			h := &handlers.Handler{}
			h.CheckInternalCallersWith(fakeAPIServer(t, func() pods { return tc.billing }))
			srv := routes(h, []byte("secret"), nil, "*", &ready)
			for _, route := range routesUnderTest {
				req := httptest.NewRequest(route.method, route.path, strings.NewReader(`{"order_id":"o-1"}`))
				if tc.authorization != "" {
					req.Header.Set("Authorization", tc.authorization)
				}
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				if rec.Code != tc.want {
					t.Errorf("%s %s = %d, want %d", route.method, route.path, rec.Code, tc.want)
				}
			}
		})
	}
}

// The check sits on the mount: a path below it that no route serves is refused
// before the router answers, so a route added later cannot be served without
// the check.
func TestInternalRoutes_TheMountCarriesTheCheck(t *testing.T) {
	var ready atomic.Bool
	h := &handlers.Handler{}
	h.CheckInternalCallersWith(fakeAPIServer(t, func() []map[string]any { return []map[string]any{} }))
	srv := routes(h, []byte("secret"), nil, "*", &ready)
	for authorization, want := range map[string]int{
		"": http.StatusUnauthorized, "Bearer billing": http.StatusNotFound,
	} {
		req := httptest.NewRequest(http.MethodGet, "/tenant/internal/not-a-route", nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Authorization %q = %d, want %d", authorization, rec.Code, want)
		}
	}
}

// One running service, one upgrade: the grace lasts as long as the older
// billing Pod and ends with it, without a restart and without a clock.
func TestInternalRoutes_TheGraceEndsWithTheRollout(t *testing.T) {
	older := billingPod("Running", false, "kube-api-access")
	olderEnding := billingPod("Running", true, "kube-api-access")
	newer := billingPod("Running", false, "kube-api-access", "organizations-token")
	var billing []map[string]any
	h := &handlers.Handler{}
	h.CheckInternalCallersWith(fakeAPIServer(t, func() []map[string]any { return billing }))
	var ready atomic.Bool
	srv := routes(h, []byte("secret"), nil, "*", &ready)
	for _, step := range []struct {
		name string
		pods []map[string]any
		want int
	}{
		{"before the new Pod", []map[string]any{older}, http.StatusNotFound},
		{"both Pods", []map[string]any{older, newer}, http.StatusNotFound},
		{"the older Pod ends", []map[string]any{olderEnding, newer}, http.StatusNotFound},
		{"rolled out", []map[string]any{newer}, http.StatusUnauthorized},
	} {
		billing = step.pods
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tenant/internal/not-a-route", nil))
		if rec.Code != step.want {
			t.Errorf("%s: a call without a token = %d, want %d", step.name, rec.Code, step.want)
		}
	}
}

// Outside a cluster nothing is wired, and nobody is admitted.
func TestInternalRoutes_NothingWiredAdmitsNobody(t *testing.T) {
	var ready atomic.Bool
	srv := routes(&handlers.Handler{}, []byte("secret"), nil, "*", &ready)
	for _, authorization := range []string{"", "Bearer billing"} {
		req := httptest.NewRequest(http.MethodGet, "/tenant/internal/not-a-route", nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("Authorization %q = %d, want 401", authorization, rec.Code)
		}
	}
}
