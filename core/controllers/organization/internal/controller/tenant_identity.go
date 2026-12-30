// tenant_identity.go — the identity step of the organization-controller
// (CTL-203).
//
// An Organization's console signs in through the client catalyst-ui of the
// Sovereign realm. Keycloak accepts a sign-in only for a callback the client
// lists, and it matches only a trailing `*` (#6509), so the console callback
// `https://console.<subdomain>.<parentDomain>/*` of each Organization is
// registered on that client. The organization-controller is the one writer of
// that registration: Reconcile runs the identity step once per pass, right
// after the DNS step that writes the console host, and every status it writes
// carries the step's outcome as the condition IdentityReady, in one of three
// states:
//
//   - True, ClientRegistered: the callback is on the client, registered now or
//     already there;
//   - False, refused, with the reason: ClientNotFound (the realm holds no client
//     catalyst-ui yet: its import has not run) or KeycloakError (any other
//     failure: the token, the read or the write of the client); both are
//     retried;
//   - Unknown, NotAttempted: the Organization has no console host of its own,
//     or the pass stopped before the step. Never True from a step that did not
//     register.
//
// The message of each state is fixed and names only the callback: the text of
// an error (an address, a port, an answer) goes to the log and never into the
// status, so a pass that fails as the one before writes no status. No secret
// reaches the message or the log: a refused token request is reported by its
// status code and RFC 6749 error code only (keycloak.go).
//
// The teardown of the tenant networking removes the callback when the
// Organization is deleted (DeregisterOrgConsoleRedirectURI). The console
// pipeline of catalyst-api checked four clients of a realm of the
// Organization's own Keycloak until CTL-203; that check wrote nothing, ran on no
// Sovereign (no chart gives it a token) and is deleted.

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

const (
	identityReadyType          = "IdentityReady"
	identityReasonRegistered   = "ClientRegistered"
	identityReasonNotAttempted = "NotAttempted"
	identityReasonNoClient     = "ClientNotFound"
	identityReasonError        = "KeycloakError"
)

func identityCondition(status, reason, message string) orgapi.Condition {
	return orgapi.Condition{Type: identityReadyType, Status: status, Reason: reason, Message: message,
		LastTransitionTime: metav1.NewTime(time.Now())}
}

// identityNotReached is IdentityReady on a status written before the identity
// step ran.
func identityNotReached() orgapi.Condition {
	return identityCondition("Unknown", identityReasonNotAttempted, "the reconcile stopped before the identity step")
}

// identityStep is the identity step of Reconcile: it registers the console
// callback of the Organization on the client catalyst-ui of the Sovereign realm
// and returns the condition IdentityReady and whether the pass must be retried.
// The console subdomain defaults to spec.slug, as the console route's host does
// (reconcileTenantRoute), so a custom spec.tenantPublic.subdomain registers the
// host actually served.
func (r *Reconciler) identityStep(ctx context.Context, org *orgapi.Organization) (orgapi.Condition, bool) {
	parentDomain := strings.TrimSpace(org.Spec.TenantPublic.ParentDomain)
	if parentDomain == "" {
		// The Organization signs in on the Sovereign-admin host, which the
		// realm import already lists on the client.
		return identityCondition("Unknown", identityReasonNotAttempted,
			"the Organization has no console host of its own (no spec.tenantPublic.parentDomain): no callback to register"), false
	}
	subdomain := strings.TrimSpace(org.Spec.TenantPublic.Subdomain)
	if subdomain == "" {
		subdomain = org.Spec.Slug
	}
	callback, _ := orgConsoleRedirectURI(subdomain, parentDomain)
	err := r.Keycloak.RegisterOrgConsoleRedirectURI(ctx, subdomain, parentDomain)
	switch {
	case err == nil:
		return identityCondition("True", identityReasonRegistered, fmt.Sprintf(
			"the console callback %s is registered on the client %s of the Sovereign realm", callback, catalystUIClientID)), false
	case errors.Is(err, errClientNotFound):
		r.Log.Error(err, "identity step: the Sovereign realm holds no client catalyst-ui yet (requeue)", "organization", org.Name)
		return identityCondition("False", identityReasonNoClient, fmt.Sprintf(
			"the Sovereign realm holds no client %s yet: the console callback %s is not registered; retried", catalystUIClientID, callback)), true
	default:
		r.Log.Error(err, "identity step: the console callback was not registered (requeue)", "organization", org.Name)
		return identityCondition("False", identityReasonError, fmt.Sprintf(
			"the Keycloak of the Sovereign did not register the console callback %s on the client %s; retried, the error is in the controller's log",
			callback, catalystUIClientID)), true
	}
}
