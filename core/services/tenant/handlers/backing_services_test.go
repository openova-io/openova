package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The provisioning service answers only to a member of the Organization, so the
// tenant service asks it in its caller's name and names the Organization.
func TestFetchPodStatuses_AsksInTheCallersName(t *testing.T) {
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/provisioning/backing-services" || q.Get("tenant_id") != "org-a" ||
			q.Get("slug") != "acme" || q.Get("services") != "postgres" {
			t.Errorf("asked for %s", r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer the-caller" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"services":[{"slug":"postgres","pod_status":"running"}]}`))
	}))
	defer prov.Close()

	h := &Handler{ProvisioningURL: prov.URL}
	req := httptest.NewRequest(http.MethodGet, "/organizations/org-a/backing-services", nil)
	req.Header.Set("Authorization", "Bearer the-caller")
	if got, _ := h.fetchPodStatuses(req, "org-a", "acme", []string{"postgres"}); got["postgres"].PodStatus != "running" {
		t.Errorf("statuses = %v, want postgres running", got)
	}
	req.Header.Del("Authorization")
	if got, _ := h.fetchPodStatuses(req, "org-a", "acme", []string{"postgres"}); len(got) != 0 {
		t.Errorf("without a caller: %v, want none", got)
	}
}
