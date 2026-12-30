// marketplace_settings.go — Sovereign Settings → "Marketplace mode" toggle.
//
// Operators of a live Sovereign reach this surface from the console's
// Settings → Marketplace nav entry. The page exposes a single toggle
// (Enable / Disable) plus three brand fields (Name, Tagline, Primary
// colour). Saving POSTs to:
//
//	POST /api/v1/sovereigns/{id}/marketplace
//
// The handler does NOT touch the in-cluster objects directly — runtime
// cluster state must trace back to a git commit, not to an out-of-band
// kubectl apply. The seam is the Sovereign's intent repository (CTL-220):
//
//  1. Look up the deployment by id (h.deployments.Load).
//  2. Verify ownership (#689) so a hostile probe can't mutate someone
//     else's Sovereign.
//  3. Refuse a deployment that is not the Sovereign this catalyst-api runs
//     on: a Sovereign sets its own settings, never another's.
//  4. Commit, through the commit library of package intent, the values
//     ingress.marketplace.enabled and marketplace.brand.* to the key
//     values.yaml of ConfigMap catalyst-platform-settings in
//     clusters/<fqdn>/intent/settings/platform-values.yaml
//     (intent.UpdateSetting). The other keys of that file are kept.
//  5. Flux applies the ConfigMap; the kit's HelmRelease bp-catalyst-platform
//     reads it through valuesFrom (after the defaults ConfigMap
//     catalyst-platform-defaults) and re-renders the marketplace HTTPRoutes
//     off ingress.marketplace.enabled. No chart template reads marketplace.brand yet.
//  6. Answer 200 with { commitSha, appliedAt } once the ConfigMap carries
//     the change, or 202 with the same body when it does not within the
//     sync wait, so the UI can surface "Reconciling…" → "Applied".
//
// The handler never runs the git command line and never edits the kit
// (clusters/_template) or another repository.
package handler

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// MarketplaceBrand carries the branding fields the chart renders into
// the storefront ConfigMap. Empty strings fall back to the chart's
// defaults — see products/catalyst/chart/values.yaml for the
// authoritative defaults table.
type MarketplaceBrand struct {
	Name         string `json:"name"`
	Tagline      string `json:"tagline"`
	PrimaryColor string `json:"primaryColor"`
}

// SetMarketplaceRequest is the body of POST /sovereigns/{id}/marketplace.
//
// Enabled toggles `ingress.marketplace.enabled` of the Sovereign's
// settings. Brand is applied only when Enabled=true — disabling preserves
// the brand fields of the settings so a re-enable (without re-typing)
// reuses the operator's previous values.
type SetMarketplaceRequest struct {
	Enabled bool             `json:"enabled"`
	Brand   MarketplaceBrand `json:"brand"`
}

// SetMarketplaceResponse echoes the commit SHA + timestamp of the
// settings commit so the UI can render "Applied at <ts>".
type SetMarketplaceResponse struct {
	DeploymentID  string `json:"deploymentId"`
	SovereignFQDN string `json:"sovereignFQDN"`
	Enabled       bool   `json:"enabled"`
	CommitSHA     string `json:"commitSha"`
	AppliedAt     string `json:"appliedAt"`
}

// HandleGetMarketplace returns the current marketplace-enabled state for
// the deployment so the Sovereign Console MarketplaceSettings page can
// initialise its toggle to the actual value instead of always defaulting
// to false. Backed by the in-memory deployment record's
// Request.MarketplaceEnabled field (set at prov time; HandleSetMarketplace
// commits the settings but does NOT reflect them back into the record —
// so this read is best-effort and may lag a recent toggle; the UI shows
// "Reconciling" during that window).
//
// Founder caught on t140 (2026-05-17): "/settings/marketplace shows
// disabled, the marketplace is still working" — the UI toggle hardcoded
// false on mount instead of reflecting the chart's actual state.
//
// GET /api/v1/sovereigns/{id}/marketplace
//
// Response:
//   - 200 {"deploymentId","sovereignFQDN","enabled","brand"}
//   - 404 deployment unknown, or ownership mismatch (404, not 403, per #689)
func (h *Handler) HandleGetMarketplace(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	val, ok := h.deployments.Load(id)
	if !ok {
		http.Error(w, "deployment not found", http.StatusNotFound)
		return
	}
	dep := val.(*Deployment)
	if !h.checkOwnership(w, r, dep) {
		return
	}
	dep.mu.Lock()
	enabled := dep.Request.MarketplaceEnabled
	sovereignFQDN := strings.TrimSpace(dep.Request.SovereignFQDN)
	dep.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"deploymentId":  id,
		"sovereignFQDN": sovereignFQDN,
		"enabled":       enabled,
		"brand": MarketplaceBrand{
			Name:         "",
			Tagline:      "",
			PrimaryColor: "",
		},
	})
}

// HandleSetMarketplace is the chi handler for
// POST /api/v1/sovereigns/{id}/marketplace.
//
// Response codes:
//   - 200 OK when the settings ConfigMap carries the change (commit SHA in
//     body); 202 Accepted with the same body when it does not yet within
//     the sync wait
//   - 400 Bad Request when the body cannot be parsed or the primary
//     colour is not #RRGGBB
//   - 404 Not Found when the deployment id is unknown
//   - 409 Conflict when SovereignFQDN is empty (deployment not yet past
//     Phase-0) or names another Sovereign than this one
//   - 503 Service Unavailable when the commit library or the informer
//     cache is not configured, or Git is unavailable
//   - 500 on any other failure of the commit (details in body)
func (h *Handler) HandleSetMarketplace(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	val, ok := h.deployments.Load(id)
	if !ok {
		http.Error(w, "deployment not found", http.StatusNotFound)
		return
	}
	dep := val.(*Deployment)
	// #689 ownership gate — 404 (not 403) on mismatch so deployment ids
	// can't be enumerated via response-code probing.
	if !h.checkOwnership(w, r, dep) {
		return
	}

	dep.mu.Lock()
	sovereignFQDN := strings.TrimSpace(dep.Request.SovereignFQDN)
	dep.mu.Unlock()
	if sovereignFQDN == "" {
		http.Error(w, "sovereignFQDN missing — deployment not past Phase 0", http.StatusConflict)
		return
	}

	var body SetMarketplaceRequest
	if err := decodeJSONBody(r, &body); err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Validate brand on enable — we don't reject empty fields (the chart
	// has safe defaults), but a primaryColor that's not a 7-char hex is
	// rejected so a typo doesn't ship to the storefront and 500 the
	// chart's CSS template.
	if body.Enabled && body.Brand.PrimaryColor != "" {
		if !isValidHexColor(body.Brand.PrimaryColor) {
			http.Error(w, "brand.primaryColor must be #RRGGBB hex", http.StatusBadRequest)
			return
		}
	}

	d, err := intent.Ready(r.Context(), h.appIntent, intent.PlatformOrg)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	// The settings live in this Sovereign's own intent repository: a
	// catalyst-api never commits the settings of another Sovereign.
	if d.FQDN != sovereignFQDN {
		http.Error(w, fmt.Sprintf("deployment %s is Sovereign %q; this catalyst-api sets the settings of %q only", id, sovereignFQDN, d.FQDN), http.StatusConflict)
		return
	}

	values := marketplaceValues(body)
	state := "disabled"
	if body.Enabled {
		state = "enabled"
	}
	out, err := intent.UpdateSetting(r.Context(), d, intent.PlatformValues, values,
		"Marketplace mode "+state+" on "+sovereignFQDN, "", intentAuthor(r.Context()), gitwrite.ViaAPI)
	if err != nil {
		h.log.Error("marketplace settings: commit failed",
			"deploymentId", id,
			"sovereignFQDN", sovereignFQDN,
			"err", err,
		)
		intent.WriteRefusal(w, err)
		return
	}

	intent.Answer(w, out, intent.OfferRepo, out.Status(http.StatusOK), SetMarketplaceResponse{
		DeploymentID:  id,
		SovereignFQDN: sovereignFQDN,
		Enabled:       body.Enabled,
		CommitSHA:     out.Commit,
		AppliedAt:     time.Now().UTC().Format(time.RFC3339),
	})
}

// marketplaceValues is the change of the platform values body makes: the
// toggle always; a brand field only when the marketplace is enabled and
// the field is set, so a disable keeps the brand for the next enable.
func marketplaceValues(body SetMarketplaceRequest) map[string]interface{} {
	values := map[string]interface{}{"ingress.marketplace.enabled": body.Enabled}
	if !body.Enabled {
		return values
	}
	for path, v := range map[string]string{
		"marketplace.brand.name":         body.Brand.Name,
		"marketplace.brand.tagline":      body.Brand.Tagline,
		"marketplace.brand.primaryColor": body.Brand.PrimaryColor,
	} {
		if v != "" {
			values[path] = v
		}
	}
	return values
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

// mapChild returns the Node at key inside a MappingNode, or nil.
func mapChild(parent *yaml.Node, key string) *yaml.Node {
	if parent == nil || parent.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			return parent.Content[i+1]
		}
	}
	return nil
}

// mapStringValue returns the scalar string at key inside a MappingNode.
func mapStringValue(parent *yaml.Node, key string) string {
	c := mapChild(parent, key)
	if c == nil || c.Kind != yaml.ScalarNode {
		return ""
	}
	return c.Value
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// isValidHexColor returns true when s is a 7-char "#RRGGBB" hex string.
// We accept lowercase + uppercase A-F; reject 3-char shorthand and any
// prefix the chart's CSS template doesn't safely handle.
func isValidHexColor(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	for i := 1; i < 7; i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}
