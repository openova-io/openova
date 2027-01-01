package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

// reviews is a stand-in of the TokenReview: the token names its account.
type reviews map[string]string

func (v reviews) Review(_ context.Context, token string) (string, error) {
	switch user := v[token]; user {
	case "":
		return "", tokenreview.ErrTokenRejected
	case "cut":
		return "", errors.New("the API server does not answer")
	default:
		return user, nil
	}
}

// pod is one pod of the cluster's list, as the API writes it.
func pod(name, phase, ready, class string, labels ...string) string {
	set := map[string]string{}
	for _, l := range labels {
		k, v, _ := strings.Cut(l, "=")
		set[k] = v
	}
	raw, _ := json.Marshal(set)
	return fmt.Sprintf(`{"metadata":{"name":%q,"labels":%s},"spec":{"priorityClassName":%q},"status":{"phase":%q,"conditions":[{"type":"PodScheduled","status":"True"},{"type":"Ready","status":%q}]}}`,
		name, raw, class, phase, ready)
}

func podList(pods ...string) string {
	return `{"kind":"PodList","apiVersion":"v1","items":[` + strings.Join(pods, ",") + `]}`
}

// askReady is the organizations service's question, through the mounted routes.
func askReady(h *Handler, slug, bearer string) (int, []string, string) {
	r := httptest.NewRequest(http.MethodGet, "/provisioning/internal/organizations/"+slug+"/ready-applications", nil)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	Serve(h.Routes(), []byte("secret"), nil).ServeHTTP(rec, r)
	var answer struct {
		Applications []string `json:"applications"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &answer)
	return rec.Code, answer.Applications, rec.Body.String()
}

func TestReadyApplications_NamesWhatTheCustomerCanUse(t *testing.T) {
	website := []string{"app.kubernetes.io/name=bp-wordpress-tenant", "app.kubernetes.io/instance=wordpress-tenant-a"}
	for name, tc := range map[string]struct {
		pod  string
		want string
	}{
		"the Application the order bought": {pod("w-1", "Running", "True", "", website...), "wordpress-tenant-a"},
		"not ready yet":                    {pod("w-1", "Running", "False", "", website...), ""},
		"not running":                      {pod("w-1", "Pending", "False", "", website...), ""},
		"ended":                            {pod("w-1", "Succeeded", "True", "", website...), ""},
		"its database alone":               {pod("db-1", "Running", "True", "", append([]string{"cnpg.io/cluster=db"}, website...)...), ""},
		"a job of it":                      {pod("j-1", "Running", "True", "", append([]string{"job-name=j"}, website...)...), ""},
		"the agent workspace that was bought": {pod("a-0", "Running", "True", orgPlatformPriorityClass,
			"app.kubernetes.io/name=bp-agenity", "app.kubernetes.io/instance=agenity-a"), "agenity-a"},
		"the website every Organization is given": {pod("w-2", "Running", "True", "",
			"app.kubernetes.io/name=bp-wordpress-tenant", "app.kubernetes.io/instance=bp-wordpress-tenant"), "bp-wordpress-tenant"},
		"an Application added later":   {pod("ghost-1", "Running", "True", "", "app.kubernetes.io/name=ghost", "app.kubernetes.io/instance=ghost-a"), "ghost-a"},
		"a pod nobody labelled":        {pod("something-1", "Running", "True", ""), "something-1"},
		"one inside the vCluster":      {pod("books-1-x-acme-x-vcluster", "Running", "True", "", "vcluster.loft.sh/managed-by=vcluster", "vcluster.loft.sh/namespace=acme"), "books-1"},
		"the DNS of the vCluster":      {pod("coredns-1-x-kube-system-x-vcluster", "Running", "True", "", "vcluster.loft.sh/managed-by=vcluster", "vcluster.loft.sh/namespace=kube-system"), ""},
		"the vCluster":                 {pod("vcluster-0", "Running", "True", "", "app=vcluster"), ""},
		"the platform's sign-in":       {pod("bp-keycloak-0", "Running", "True", "", "app.kubernetes.io/instance=bp-keycloak"), ""},
		"the platform, by its class":   {pod("any-0", "Running", "True", orgPlatformPriorityClass, "app.kubernetes.io/instance=any"), ""},
		"the platform's agent runtime": {pod("bp-agenity-0", "Running", "True", "", "app.kubernetes.io/name=bp-agenity", "app.kubernetes.io/instance=bp-agenity"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			var read string
			h := &Handler{InternalReviewer: reviews{"t": InternalCaller}, ReadCluster: func(path string) ([]byte, error) {
				read = path
				return []byte(podList(tc.pod, tc.pod)), nil
			}}
			want := []string{}
			if tc.want != "" {
				want = append(want, tc.want)
			}
			code, got, body := askReady(h, "acme", "t")
			if code != http.StatusOK || got == nil || !slices.Equal(got, want) || read != "/api/v1/namespaces/acme/pods" {
				t.Errorf("%d %s from %q, want %q", code, body, read, want)
			}
		})
	}
}

// The caller deletes on the answer, so what is not read is never "nothing".
func TestReadyApplications_AnUnreadClusterIsNoAnswer(t *testing.T) {
	for name, read := range map[string]func(string) ([]byte, error){
		"no answer":       func(string) ([]byte, error) { return nil, errors.New("refused") },
		"half an answer":  func(string) ([]byte, error) { return []byte(`{"kind":"PodList","items":[`), nil },
		"another object":  func(string) ([]byte, error) { return []byte(`{"kind":"Status","status":"Failure"}`), nil },
		"an empty object": func(string) ([]byte, error) { return []byte(`{}`), nil },
	} {
		t.Run(name, func(t *testing.T) {
			if code, _, body := askReady(&Handler{InternalReviewer: reviews{"t": InternalCaller}, ReadCluster: read}, "acme", "t"); code != http.StatusServiceUnavailable {
				t.Errorf("%d %s, want 503", code, body)
			}
		})
	}
	clearK8sEnv(t)
	if code, _, body := askReady(&Handler{InternalReviewer: reviews{"t": InternalCaller}}, "acme", "t"); code != http.StatusServiceUnavailable {
		t.Errorf("outside a cluster: %d %s, want 503", code, body)
	}
	if code, _, _ := askReady(&Handler{InternalReviewer: reviews{"t": InternalCaller}}, "a", "t"); code != http.StatusBadRequest {
		t.Errorf("not a name: %d, want 400", code)
	}
}

func TestReadyApplications_OnlyTheOrganizationsServiceAsks(t *testing.T) {
	h := &Handler{
		InternalReviewer: reviews{"billing": "system:serviceaccount:org-services:billing", "lost": "cut"},
		ReadCluster: func(string) ([]byte, error) {
			t.Error("the cluster was read for a refused caller")
			return nil, errors.New("refused")
		},
	}
	for bearer, want := range map[string]int{
		"": http.StatusUnauthorized, "unknown": http.StatusUnauthorized,
		"billing": http.StatusForbidden, "lost": http.StatusBadGateway,
	} {
		if code, _, body := askReady(h, "acme", bearer); code != want {
			t.Errorf("token %q: %d %s, want %d", bearer, code, body, want)
		}
	}
	h.InternalReviewer = nil
	if code, _, body := askReady(h, "acme", "billing"); code != http.StatusUnauthorized {
		t.Errorf("no reviewer: %d %s, want 401", code, body)
	}
}
