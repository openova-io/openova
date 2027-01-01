package handlers

import (
	"encoding/json"
	"strings"
)

// The states of an Organization's sign-in, as its console shows them.
const (
	signInReady   = "ready"   // an application can sign its users in
	signInPending = "pending" // the realm is not reported yet
	signInFailed  = "failed"  // the realm could not be brought to Ready
	signInOff     = "off"     // this Sovereign gives Organizations no realm
	signInUnknown = "unknown" // the Organization could not be read: no verdict
)

// organizationSignIn reads whether the applications of an Organization can
// sign users in. An application that needs the sign-in stays closed until this
// is ready, and the console says so instead of leaving the customer guessing.
func (h *Handler) organizationSignIn(slug string) string {
	body, err := h.k8sGet("/apis/orgs.openova.io/v1/organizations/" + slug)
	if err != nil {
		return signInUnknown
	}
	return signInOf(body, slug)
}

// signInOf is the verdict on one Organization object. It follows the rule of
// the application-controller (resolveOrgIdentity): an internal Organization
// signs in at the Sovereign's own realm; every other one needs its own realm
// reported Ready under its own name.
func signInOf(body []byte, slug string) string {
	var org struct {
		Spec struct {
			Kind string `json:"kind"`
		} `json:"spec"`
		Status struct {
			PerOrgRealm struct {
				State     string `json:"state"`
				RealmName string `json:"realmName"`
			} `json:"perOrgRealm"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &org); err != nil {
		return signInUnknown
	}
	if strings.EqualFold(strings.TrimSpace(org.Spec.Kind), "internal") {
		return signInReady
	}
	switch realm := org.Status.PerOrgRealm; realm.State {
	case "Ready":
		if realm.RealmName == slug {
			return signInReady
		}
		return signInFailed
	case "Failed":
		return signInFailed
	case "Disabled":
		return signInOff
	default:
		return signInPending
	}
}
