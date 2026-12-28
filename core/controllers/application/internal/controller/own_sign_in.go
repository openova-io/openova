package controller

// own_sign_in.go — an Application whose users sign in at its Organization is
// installed after that sign-in, and says so while it waits.
//
// There are two such sign-ins, and an Application uses one of them:
//   - the Organization's realm (ADR-0050), whose address this controller hands
//     to the charts of realmCharts as openova.identity. Without it such a chart
//     refuses to render or registers at a placeholder;
//   - the Keycloak in the Organization's namespace (orgsignin), when the
//     settings name its address. It writes the client secrets the Application
//     reads.
// Installed before its sign-in, the Application's release uses up its install
// time and fails without a word to the customer.
//
// Pattern: a level-triggered precondition. Every pass reads the sign-in's
// release again; a Pending Application is read again after UnsettledRecheck, so
// the install goes on without a hand. Only the first install waits: an
// Application that was delivered once is never held, and holding writes and
// removes nothing.

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/orgsignin"
)

// realmCharts are the charts that read the Organization's realm from
// openova.identity (TestRealmChartsAreTheChartsThatReadTheRealm holds the list
// equal to the catalog). The Blueprint's own word, spec.sso.realm, does not
// decide: Blueprints name the Organization's realm there whose charts sign in
// elsewhere.
var realmCharts = map[string]bool{
	"bp-wordpress-tenant": true,
	"bp-librechat":        true,
	"bp-cortex":           true,
	"bp-fingate":          true,
}

// realmOnItsWay are the reasons without identity values that end by
// themselves: the organization-controller writes the realm, or tries again. An
// Organization whose realm is switched off is not among them.
var realmOnItsWay = map[string]string{
	ReasonIdentityRealmNotReported: "it is being set up",
	ReasonIdentityRealmFailed:      "it could not be set up yet and is tried again",
	ReasonIdentityRealmMalformed:   "its state cannot be read yet",
}

// signsInAtTheRealm reports whether the Application takes its sign-in from
// openova.identity: its chart reads it, and no setting names another issuer
// or switches sign-in off (oidc.enabled: false).
func signsInAtTheRealm(app, bp *unstructured.Unstructured, params map[string]interface{}) bool {
	if name, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name"); !realmCharts[name] && !realmCharts[blueprintChart(bp)] {
		return false
	}
	defaults, _, _ := unstructured.NestedMap(bp.Object, "spec", "manifests", "values")
	values := mergeMaps(defaults, params)
	if on, found, err := unstructured.NestedBool(values, "oidc", "enabled"); err == nil && found && !on {
		return false
	}
	for _, block := range []string{"oidc", "identity"} {
		if issuer, _, _ := unstructured.NestedString(values, block, "issuerURL"); strings.TrimSpace(issuer) != "" {
			return false
		}
	}
	return true
}

// orgSignInIssuer is the address of the Organization's own sign-in, or, for
// one without it, the address it would have; own tells the two apart.
func orgSignInIssuer(org *unstructured.Unstructured, sovereignFQDN string) (issuer string, own bool) {
	field := func(path ...string) string {
		v, _, _ := unstructured.NestedString(org.Object, path...)
		return strings.TrimSpace(v)
	}
	pool := orgsignin.Pool(field("spec", "tenantPublic", "parentDomain"), field("spec", "sovereignRef"), sovereignFQDN)
	_, own = orgsignin.Own(org.GetLabels())
	return orgsignin.Issuer(field("spec", "slug"), pool), own
}

// namesIssuer reports whether a setting anywhere in v is the issuer. A block
// that is switched off (enabled: false) needs no sign-in.
func namesIssuer(v interface{}, issuer string) bool {
	switch t := v.(type) {
	case string:
		return strings.TrimRight(strings.TrimSpace(t), "/") == issuer
	case map[string]interface{}:
		if on, ok := t["enabled"].(bool); ok && !on {
			return false
		}
		for _, e := range t {
			if namesIssuer(e, issuer) {
				return true
			}
		}
	case []interface{}:
		for _, e := range t {
			if namesIssuer(e, issuer) {
				return true
			}
		}
	}
	return false
}

// deliveredOnce reports whether an earlier pass delivered the Application.
func deliveredOnce(app *unstructured.Unstructured) bool {
	repo, _, _ := unstructured.NestedString(app.Object, "status", "giteaRepo")
	return repo != "" || len(recordedReleaseNames(app)) > 0
}

// signInHold returns the reason and the sentence an Application waits with, or
// "" when nothing holds it. identity is the condition resolveOrgIdentity gave
// for this pass.
func (r *Reconciler) signInHold(ctx context.Context, app, org, bp *unstructured.Unstructured, params map[string]interface{}, identity condValue) (reason, message string, err error) {
	if deliveredOnce(app) {
		return "", "", nil
	}
	if state := realmOnItsWay[identity.Reason]; state != "" && signsInAtTheRealm(app, bp, params) {
		return ReasonPreparingSignIn, preparingSignIn(state), nil
	}
	issuer, own := orgSignInIssuer(org, r.Cfg.SovereignFQDN)
	if issuer == "" || !namesIssuer(params, issuer) {
		return "", "", nil
	}
	slug, _, _ := unstructured.NestedString(org.Object, "spec", "slug")
	hr, err := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace(strings.TrimSpace(slug)).
		Get(ctx, orgsignin.Release, metav1.GetOptions{})
	state := "it is not installed yet"
	switch {
	case apierrors.IsNotFound(err):
		if !own {
			return ReasonNoOwnSignIn, "The application's settings name a sign-in of this Organization, and this Organization has none of its own. " +
				"Name the sign-in it uses; the application then installs by itself.", nil
		}
	case err != nil:
		return "", "", fmt.Errorf("read the Organization's sign-in: %w", err)
	default:
		status, _, detail := readReadyCondition(hr)
		if status == "True" {
			return "", "", nil
		}
		state = "it is being installed"
		if status == "False" && detail != "" {
			state = "it reports: " + detail
		}
	}
	return ReasonPreparingSignIn, preparingSignIn(state), nil
}

// preparingSignIn is the sentence of a hold that ends by itself.
func preparingSignIn(state string) string {
	return "Preparing sign-in for this Organization (" + state + "). " +
		"The application installs by itself when the sign-in is ready."
}
