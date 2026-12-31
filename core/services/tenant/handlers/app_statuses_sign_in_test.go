package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchPodStatusesCarriesTheSignIn(t *testing.T) {
	for name, c := range map[string]struct {
		code       int
		body, want string
	}{
		"failed is passed on":      {200, `{"services":[{"slug":"wordpress","pod_status":"Pending"}],"sign_in":"failed"}`, "failed"},
		"an older provisioning":    {200, `{"services":[]}`, "unknown"},
		"provisioning is not well": {502, ``, "unknown"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.code)
			_, _ = w.Write([]byte(c.body))
		}))
		_, got := (&Handler{ProvisioningURL: srv.URL}).fetchPodStatuses(httptest.NewRequest(http.MethodGet, "/", nil), "org-a", "acme", []string{"wordpress"})
		srv.Close()
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
