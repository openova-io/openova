package controller

// CTL-208 — the controller side of the per-Organization substrate the
// org-tenants overlay used to carry (gitops/org_tenant.go renders it): which
// Organizations get it, the inputs read from the Organization and the
// Sovereign, and the own-domain check the overlay's caller ran at signup
// (ValidateBYOCNAME), now an Organization condition.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// The labels the signup funnel writes on the Organizations it makes
// (catalyst-api org_tenant_org_cr.go): only those carry the substrate.
const (
	orgSourceLabel      = "openova.io/source"
	orgSourceFunnel     = "org-tenant-funnel"
	orgTenantIDLabel    = "openova.io/tenant-id"
	ownDomainCondition  = "OwnDomainValidated"
	ownDomainLookupWait = 5 * time.Second
)

// retiredSourceHoldReason is the reason of the Ready condition while
// errRetiredSourceLive holds the Organization back. fail sets no requeue for
// it: the hold ends by an event of the source, never by a timer.
const retiredSourceHoldReason = "RetiredSourceLive"

// errRetiredSourceLive is the hold (CTL-208): the retired org-tenants source is
// present and not suspended, so it may still apply the Organization's Keycloak
// and Certificate.
var errRetiredSourceLive = errors.New("the retired source " + sourcehandover.Namespace + "/" + sourcehandover.Name +
	" is not suspended and may still apply the Organization's Keycloak and Certificate; the controller writes them once it is suspended or gone")

// isFunnelOrg reports whether the signup funnel made org and gives its tenant id.
func isFunnelOrg(org *orgapi.Organization) (string, bool) {
	if org.Labels[orgSourceLabel] != orgSourceFunnel {
		return "", false
	}
	id := strings.TrimSpace(org.Labels[orgTenantIDLabel])
	return id, id != ""
}

// orgTenantInputs returns the inputs of the per-Organization Keycloak and
// Certificate, or nil for an Organization the funnel did not make. An error
// (an unreadable or invalid mail setting) stops the render, as it stopped the
// overlay's: a realm is never written with a relay guessed.
func (r *Reconciler) orgTenantInputs(ctx context.Context, org *orgapi.Organization) (*gitops.OrgTenantInputs, error) {
	id, ok := isFunnelOrg(org)
	if !ok {
		return nil, nil
	}
	// CTL-208 — one writer. While the retired org-tenants source may still
	// apply these objects (present and not suspended, as after an upgrade run
	// without the chart's hooks), the controller holds its own copy back. The
	// hold sets no timer: the watch on that one Kustomization
	// (organization_watches.go) enqueues the Organization when it is suspended
	// or gone. An error reading it is an ordinary render failure, retried.
	if live, err := sourcehandover.Live(ctx, r.Client); err != nil {
		return nil, fmt.Errorf("read the retired source %s/%s: %w", sourcehandover.Namespace, sourcehandover.Name, err)
	} else if live {
		return nil, errRetiredSourceLive
	}
	parent := strings.TrimSpace(org.Spec.TenantPublic.ParentDomain)
	if parent == "" {
		parent = strings.TrimSpace(org.Spec.SovereignRef)
	}
	in := &gitops.OrgTenantInputs{
		TenantID:     id,
		ParentDomain: parent,
		OwnDomain:    org.Spec.TenantPublic.OwnDomain,
		CompanyName:  strings.TrimSpace(org.Spec.DisplayName),
	}
	if len(org.Spec.Owners) > 0 {
		in.AdminEmail = strings.TrimSpace(org.Spec.Owners[0].Email)
	}
	host, port, err := r.realmMailRelay(ctx)
	if err != nil {
		return nil, err
	}
	in.RealmSMTPHost, in.RealmSMTPPort = host, port
	if in.KeycloakChartVersion, err = r.keycloakChartVersion(ctx); err != nil {
		return nil, err
	}
	return in, nil
}

// The bootstrap kit's Keycloak HelmRelease
// (clusters/_template/bootstrap-kit/09-keycloak.yaml). Its
// spec.chart.spec.version is the ONE source of the bp-keycloak version of every
// Organization's own Keycloak (CTL-208): a kit bump moves both, and the watch
// on this release re-renders every funnel Organization.
const (
	kitKeycloakNamespace = "flux-system"
	kitKeycloakName      = gitops.OrgTenantKeycloakRelease // the kit's release bears the same name
)

// keycloakVersionHoldReason is the reason of the Ready condition while
// errKitKeycloakUnknown holds the Organization back. fail sets no requeue for
// it: the watch on the kit's HelmRelease ends the hold.
const keycloakVersionHoldReason = "KeycloakVersionUnknown"

// errKitKeycloakUnknown: the kit's Keycloak HelmRelease is absent or names no
// version, so the Organization's Keycloak is not written (never with "*").
var errKitKeycloakUnknown = errors.New("the bp-keycloak version of the Organization's Keycloak is read from the bootstrap kit's HelmRelease " +
	kitKeycloakNamespace + "/" + kitKeycloakName + ", and it")

// keycloakChartVersion is the bp-keycloak version of the Organization's own
// Keycloak: the override when the chart sets one (env
// CATALYST_ORG_BP_KEYCLOAK_VER), else spec.chart.spec.version of the kit's
// HelmRelease. That release absent or without a version is
// errKitKeycloakUnknown; any other read error is an ordinary render failure.
func (r *Reconciler) keycloakChartVersion(ctx context.Context) (string, error) {
	if v := strings.TrimSpace(r.OrgKeycloakChartVersion); v != "" {
		return v, nil
	}
	reader := r.PodReader
	if reader == nil {
		reader = r.Client
	}
	key := client.ObjectKey{Namespace: kitKeycloakNamespace, Name: kitKeycloakName}
	hr := watchObject(helmReleaseGVK)
	if err := reader.Get(ctx, key, hr); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("%w is not found; the Organization is written once it exists", errKitKeycloakUnknown)
		}
		return "", fmt.Errorf("read the HelmRelease %s: %w", key, err)
	}
	if v := chartVersionOf(hr); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%w names no chart version; the Organization is written once it names one", errKitKeycloakUnknown)
}

// chartVersionOf is a HelmRelease's spec.chart.spec.version, trimmed; absent,
// or not unstructured, is "".
func chartVersionOf(obj client.Object) string {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u == nil {
		return ""
	}
	v, _, _ := unstructured.NestedString(u.Object, "spec", "chart", "spec", "version")
	return strings.TrimSpace(v)
}

// realmMailRelay reads the relay the realms send through from the Sovereign's
// variables document (flux-system/sovereign-variables, contract C5), with the
// meaning catalyst-api's reader gave it: no document, or one without a key of
// C5, is the fallback relay; MAIL_MODE local, parent or none is no relay; relay is
// MAIL_RELAY_HOST (lower case, no closing dot) and MAIL_RELAY_PORT (default
// 587). A mail mode, host or port the contract does not allow is an error.
func (r *Reconciler) realmMailRelay(ctx context.Context) (string, string, error) {
	reader := r.PodReader
	if reader == nil {
		reader = r.Client
	}
	key := client.ObjectKey{Namespace: upstream.Namespace, Name: upstream.Name}
	var cm corev1.ConfigMap
	if err := reader.Get(ctx, key, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return gitops.DefaultOrgRealmSMTPHost, gitops.DefaultOrgRealmSMTPPort, nil
		}
		return "", "", fmt.Errorf("read the ConfigMap %s: %w", key, err)
	}
	return mailRelayOf(cm.Data)
}

// mailRelayOf is the mail part of the variables document's meaning.
func mailRelayOf(data map[string]string) (string, string, error) {
	c5 := false
	for k := range (upstream.Variables{}).ToMap() {
		if _, ok := data[k]; ok {
			c5 = true
			break
		}
	}
	if !c5 {
		return gitops.DefaultOrgRealmSMTPHost, gitops.DefaultOrgRealmSMTPPort, nil
	}
	mode := strings.TrimSpace(data["MAIL_MODE"])
	switch mode {
	case "local", "none", "parent":
		return "", "", nil
	case "relay":
	default:
		return "", "", fmt.Errorf("the variables document is invalid: MAIL_MODE %q is not an allowed value", mode)
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(data["MAIL_RELAY_HOST"]), "."))
	if !isRelayHostName(host) {
		return "", "", fmt.Errorf("the variables document is invalid: MAIL_RELAY_HOST %q is not an allowed value", data["MAIL_RELAY_HOST"])
	}
	port := strings.TrimSpace(data["MAIL_RELAY_PORT"])
	if port == "" {
		port = gitops.DefaultOrgRealmSMTPPort
	}
	n, ok := relayPortNumber(port)
	if !ok {
		return "", "", fmt.Errorf("the variables document is invalid: MAIL_RELAY_PORT %q is not an allowed value", port)
	}
	return host, strconv.Itoa(n), nil
}

// isRelayHostName: at most 253 characters, labels of 1 to 63 lower-case
// letters, digits or hyphens that neither begin nor end with a hyphen.
func isRelayHostName(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// relayPortNumber parses a decimal port from 1 to 65535 of at most five digits.
func relayPortNumber(s string) (int, bool) {
	if s == "" || len(s) > 5 {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

// ownDomainValidatedCondition is the own-domain check of a funnel Organization
// that brought its own domain: console.<ownDomain> must be a CNAME to the
// Sovereign or to one of the names the funnel accepted (a suffix match, as
// catalyst-api's ValidateBYOCNAME). ok is false for any other Organization,
// which carries no such condition. The Certificate renders either way; the
// condition says, in plain words, why it can or cannot be issued yet.
func (r *Reconciler) ownDomainValidatedCondition(ctx context.Context, org *orgapi.Organization) (orgapi.Condition, bool) {
	if _, funnel := isFunnelOrg(org); !funnel {
		return orgapi.Condition{}, false
	}
	own := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(org.Spec.TenantPublic.OwnDomain), "."))
	if own == "" {
		return orgapi.Condition{}, false
	}
	host := "console." + own
	lookup := r.LookupCNAME
	if lookup == nil {
		lookup = net.DefaultResolver.LookupCNAME
	}
	lctx, cancel := context.WithTimeout(ctx, ownDomainLookupWait)
	defer cancel()
	cname, err := lookup(lctx, host)
	if err != nil {
		var dnsErr *net.DNSError
		why := err.Error()
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			why = "no such record"
		}
		return ownDomainCond("False", "LookupFailed",
			fmt.Sprintf("The CNAME of %s could not be read (%s); point it at %s.", host, why, strings.Join(ownDomainTargets(org), " or "))), true
	}
	got := strings.ToLower(strings.TrimSuffix(cname, "."))
	for _, t := range ownDomainTargets(org) {
		if got == t || strings.HasSuffix(got, "."+t) {
			return ownDomainCond("True", "CNAMEMatches",
				fmt.Sprintf("%s is a CNAME to %s, a name of this Sovereign.", host, got)), true
		}
	}
	return ownDomainCond("False", "CNAMEMismatch",
		fmt.Sprintf("%s is a CNAME to %s; it must point at %s.", host, got, strings.Join(ownDomainTargets(org), " or "))), true
}

// ownDomainTargets are the names console.<ownDomain> may point at: the
// Sovereign, the Organization's parent zone and the names the funnel recorded.
func ownDomainTargets(org *orgapi.Organization) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	add(org.Spec.SovereignRef)
	add(org.Spec.TenantPublic.ParentDomain)
	for _, t := range org.Spec.TenantPublic.OwnDomainTargets {
		add(t)
	}
	return out
}

func ownDomainCond(status, reason, message string) orgapi.Condition {
	return orgapi.Condition{
		Type:               ownDomainCondition,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.NewTime(time.Now()),
	}
}
