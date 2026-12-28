package handlers

import (
	"log/slog"
	"net/http"
	"os"
	"strings"
)

// callTenant sends a request to an internal route of the organizations
// service with billing's projected service-account token (chart: billing.yaml,
// volume organizations-token; its audience is InternalAudience of
// core/services/tenant/handlers/internal_caller.go). The kubelet renews the file, so it is read
// at every call. Without a readable token the call still goes out: the
// organizations service decides, and its refusal is logged by the caller.
func (h *Handler) callTenant(req *http.Request) (*http.Response, error) {
	if h.TenantTokenFile != "" {
		token, err := os.ReadFile(h.TenantTokenFile)
		if err != nil {
			slog.Error("no service-account token for the organizations service", "path", req.URL.Path, "error", err)
		} else {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		}
	}
	return http.DefaultClient.Do(req)
}
