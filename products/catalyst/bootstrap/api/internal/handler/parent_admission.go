// Package handler: parent_admission.go
//
// The admission rule of a parent (a catalyst-api that creates Sovereigns, not
// the one that runs inside a Sovereign). Anybody who can sign in may create an
// environment with credentials he brings himself. The parent's OWN credentials
// (the operator's cloud keys, the registrar key, the two registry tokens) are
// used for a sovereign-admin only, and a deployment record that names no owner
// opens to a sovereign-admin only. The question is therefore never "may he
// create" but "may the parent's own files be filled in for him".
package handler

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// parentAdminEmailsEnv lists the mailboxes that hold the sovereign-admin tier
// on a parent, separated by commas. Empty or unset = nobody.
const parentAdminEmailsEnv = "CATALYST_PARENT_ADMIN_EMAILS"

// isParentAdminEmail reports whether email is named in parentAdminEmailsEnv:
// the whole address, ignoring case. A Sovereign never reads the list; its
// administrators are the /sovereign-admins group and OPERATOR_EMAIL.
func isParentAdminEmail(email string) bool {
	email = strings.TrimSpace(email)
	if email == "" || isChroot() {
		return false
	}
	for _, admin := range strings.Split(os.Getenv(parentAdminEmailsEnv), ",") {
		if strings.EqualFold(strings.TrimSpace(admin), email) {
			return true
		}
	}
	return false
}

// callerIsSovereignAdmin reports whether the session of r has the
// sovereign-admin tier. No session is no administrator.
func callerIsSovereignAdmin(r *http.Request) bool {
	return auth.IsSovereignAdmin(auth.ClaimsFromContext(r.Context()))
}

// broughtCredentials are the credentials of a create body that
// provisioner.Request does not decode (json:"-"), so that a caller can bring
// his own instead of using the parent's. They are write-only: never logged,
// never returned, and the stored record redacts them.
type broughtCredentials struct {
	DynadotAPIKey    string `json:"dynadotAPIKey"`
	DynadotAPISecret string `json:"dynadotAPISecret"`
	GHCRPullToken    string `json:"ghcrPullToken"`
	HarborRobotToken string `json:"harborRobotToken"`
}

// stamp sets what the caller brought on req.
func (b broughtCredentials) stamp(req *provisioner.Request) {
	req.DynadotAPIKey = strings.TrimSpace(b.DynadotAPIKey)
	req.DynadotAPISecret = strings.TrimSpace(b.DynadotAPISecret)
	req.GHCRPullToken = strings.TrimSpace(b.GHCRPullToken)
	req.HarborRobotToken = strings.TrimSpace(b.HarborRobotToken)
}

// credentialMissing reports whether v is no credential: blank, or the marker a
// stored record keeps in place of one.
func credentialMissing(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || v == provisioner.RedactedMarker
}

// parentWouldFill names every credential that req lacks and the parent would
// fill from its own configuration, in the create handler or in the provisioner
// (New, Provision and the per-group apply fill the same ones again). An error
// means a credential file could not be read: the caller refuses.
func (h *Handler) parentWouldFill(req *provisioner.Request) ([]string, error) {
	var missing []string
	if req.SovereignDomainMode == "pool" {
		if credentialMissing(req.DynadotAPIKey) && h.dynadotAPIKey != "" {
			missing = append(missing, "dynadotAPIKey")
		}
		if credentialMissing(req.DynadotAPISecret) && h.dynadotAPISecret != "" {
			missing = append(missing, "dynadotAPISecret")
		}
	}
	if credentialMissing(req.GHCRPullToken) && os.Getenv("CATALYST_GHCR_PULL_TOKEN") != "" {
		missing = append(missing, "ghcrPullToken")
	}
	if credentialMissing(req.HarborRobotToken) && os.Getenv("CATALYST_HARBOR_ROBOT_TOKEN") != "" {
		missing = append(missing, "harborRobotToken")
	}
	for i, g := range provisioner.ProviderGroups(req) {
		operator, err := provisioner.OperatorCredentials(g.Provider)
		if err != nil {
			return nil, err
		}
		// A provider without an entry in the body has none of its keys.
		brought, _ := req.CredentialsFor(g.Provider)
		field := "credentials."
		if i > 0 {
			field = "credentialsByProvider." + g.Provider + "."
		}
		for _, key := range slices.Sorted(maps.Keys(operator)) {
			// The name of the installation is a setting, not a credential.
			if key != provisioner.InstallationSetting && credentialMissing(brought[key]) {
				missing = append(missing, field+key)
			}
		}
	}
	return missing, nil
}

// admitParentCredentials returns true when the parent may fill what req lacks:
// the caller is a sovereign-admin, or req lacks nothing the parent holds.
// Otherwise it writes the refusal, which names each missing credential, and
// returns false; the caller has filled and started nothing.
func (h *Handler) admitParentCredentials(w http.ResponseWriter, r *http.Request, req *provisioner.Request) bool {
	if callerIsSovereignAdmin(r) {
		return true
	}
	missing, err := h.parentWouldFill(req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "operator-credentials-unreadable", "message": err.Error()})
		return false
	}
	if len(missing) == 0 {
		return true
	}
	message := fmt.Sprintf("send your own %s: only a sovereign-admin may use the credentials of this installation", strings.Join(missing, ", "))
	var serverOnly []string
	for _, field := range missing {
		key := field[strings.LastIndex(field, ".")+1:]
		if strings.Contains(field, ".") && slices.Contains(provisioner.ServerOnlyCredentialKeys, key) {
			serverOnly = append(serverOnly, field)
		}
	}
	if len(serverOnly) > 0 {
		message += fmt.Sprintf("; %s cannot be sent in a request, so this cloud needs a sovereign-admin", strings.Join(serverOnly, ", "))
	}
	if h.log != nil {
		h.log.Info("parent credentials refused: the caller is not a sovereign-admin", "path", r.URL.Path, "missing", missing)
	}
	writeJSON(w, http.StatusForbidden, map[string]any{
		"error":   "credentials-required",
		"missing": missing,
		"message": message,
	})
	return false
}

// admitUnowned admits a request for a deployment without a known owner: a
// record that names none, or a log whose record is gone. On a parent only a
// sovereign-admin passes; anybody else gets the 404 of an unknown deployment.
// A Sovereign holds its own deployment alone, and its routes check the tier.
func (h *Handler) admitUnowned(w http.ResponseWriter, r *http.Request, id string) bool {
	if isChroot() || callerIsSovereignAdmin(r) {
		return true
	}
	if h.log != nil {
		h.log.Info("ownership-check: rejected, the deployment has no owner and the caller is not a sovereign-admin",
			"id", id, "path", r.URL.Path, "method", r.Method)
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "deployment not found"})
	return false
}
