// per_org_realm.go — organization-controller hook that find-or-creates a
// per-Org Keycloak realm (#3084 Part 2).
//
// Context: the controller's Reconcile loop already ensures a Keycloak
// GROUP at /<slug> in the SOVEREIGN realm (organization_controller.go,
// EnsureGroup). That group is NOT a per-Org realm — it shares the
// Sovereign realm's IdP + clients. Tier-3 per-Org SSO needs a realm
// NAMED after the Org slug so each Org gets its own isolation boundary
// (its own broker IdP, its own app clients). Before this hook the only
// path that created per-Org realms was the static `.Values.tenantRealms[]`
// Helm list consumed by bp-keycloak's configmap-per-org-realms.yaml +
// the sso-bridge reconciler — an operator-manual-overlay. This hook
// stitches the Organization CR to a realm via the KC admin API so the
// realm auto-provisions on Org create.
//
// The hook is idempotent: EnsureRealm is a find-or-create with a 409
// re-resolve arm (mirrors EnsureGroup), so a steady-state Organization
// CR makes zero realm writes.
//
// Failure semantics mirror iac_bootstrap.go's soft-failure model: a hard
// failure (KC unreachable, POST /admin/realms rejected) surfaces
// State=Failed + lastError on status.perOrgRealm and DOES downgrade the
// Org's Ready condition (the realm is an auth-critical artifact —
// unlike the iac-bootstrap repo, an Org without its realm cannot ever
// complete Tier-3 SSO, so the reconcile fails + requeues).
//
// Feature flag: PerOrgRealmEnabled gates the path. It defaults to
// DISABLED — cmd/main.go reads CATALYST_PER_ORG_REALM_ENABLED with
// envBoolDefaultFalse, the PR #3101 merge-readiness decision (default-on +
// fatal-on-failure on the Pillar-1 onboarding path, with EnsureRealm never
// yet run against a live Keycloak). It stays dormant until the Tier-3
// per-Org SSO walk validates it on a test Sovereign (#5373 exit criteria);
// an operator enables it per Sovereign via the controller env. When
// disabled the hook surfaces State=Disabled (parallel to iac-bootstrap's
// Disabled badge) and the reconcile continues.
//
// Finalizer: the controller adds the `orgs.openova.io/per-org-realm`
// finalizer on first observation (when the feature is enabled) and runs
// DeleteRealm when the Organization is being deleted. The finalizer is
// removed last so an interrupted teardown resumes on the next reconcile.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// PerOrgRealmFinalizer is the K8s finalizer added to every Organization
// CR (when the per-Org-realm feature is enabled) so DeleteRealm runs
// before the CR tombstones. Scoped to the orgs.openova.io API group per
// the finalizer-naming convention, parallel to IacBootstrapFinalizer.
const PerOrgRealmFinalizer = "orgs.openova.io/per-org-realm"

// reconcilePerOrgRealm find-or-creates the per-Org Keycloak realm and
// projects the result onto Organization.status.perOrgRealm. Returns the
// status sub-struct + a bool indicating whether the realm reconcile
// succeeded (false → the caller should fail the Reconcile so it requeues,
// since the realm is auth-critical). When the feature is disabled the
// status is State=Disabled and ok=true (a disabled feature is not a
// failure).
func (r *Reconciler) reconcilePerOrgRealm(ctx context.Context, org *orgapi.Organization) (orgapi.PerOrgRealmStatus, bool) {
	if !r.PerOrgRealmEnabled {
		return orgapi.PerOrgRealmStatus{
			State:     "Disabled",
			LastError: "per-Org Keycloak realm auto-wiring disabled in this controller deployment",
		}, true
	}

	realmName, err := r.Keycloak.EnsureRealm(ctx, org.Spec.Slug)
	if err != nil {
		return orgapi.PerOrgRealmStatus{
			// Keep any prior realmName on the CR so the operator console
			// can still deep-link even when the controller is mid-flight.
			RealmName: org.Status.PerOrgRealm.RealmName,
			State:     "Failed",
			LastError: truncate(err.Error(), 1024),
		}, false
	}
	return orgapi.PerOrgRealmStatus{
		RealmName: realmName,
		State:     "Ready",
	}, true
}

// teardownPerOrgRealm runs Keycloak.DeleteRealm when the Organization is
// being deleted. Returns the error so the finalizer flow can requeue on
// failure; nil means the finalizer can be removed. Absent-as-success is
// handled inside the LiveKeycloak.DeleteRealm impl (a 404 returns nil).
func (r *Reconciler) teardownPerOrgRealm(ctx context.Context, org *orgapi.Organization) error {
	if !r.PerOrgRealmEnabled {
		// Nothing to undo if the feature never ran.
		return nil
	}
	if org.Spec.Slug == "" {
		// Defensive: Reconcile enforces metadata.name == slug, but guard
		// against a malformed CR tripping the DeleteRealm empty-slug path.
		return nil
	}
	return r.Keycloak.DeleteRealm(ctx, org.Spec.Slug)
}

// ensurePerOrgRealmFinalizer adds the finalizer if missing. Returns true
// when the caller should patch the CR so subsequent code uses the
// updated copy. Mirrors ensureIacBootstrapFinalizer.
func ensurePerOrgRealmFinalizer(org *orgapi.Organization) bool {
	for _, f := range org.Finalizers {
		if f == PerOrgRealmFinalizer {
			return false
		}
	}
	org.Finalizers = append(org.Finalizers, PerOrgRealmFinalizer)
	return true
}

// removePerOrgRealmFinalizer drops the finalizer. Returns true when the
// caller should patch the CR. Mirrors removeIacBootstrapFinalizer.
func removePerOrgRealmFinalizer(org *orgapi.Organization) bool {
	keep := org.Finalizers[:0]
	removed := false
	for _, f := range org.Finalizers {
		if f == PerOrgRealmFinalizer {
			removed = true
			continue
		}
		keep = append(keep, f)
	}
	org.Finalizers = keep
	return removed
}

// perOrgRealmCondition renders the per-CR Condition for the realm
// provisioning. The condition's Type is `PerOrgRealmProvisioned`; Status
// mirrors the realm state machine. Surfacing it as a Condition (alongside
// Ready / IacRepoBootstrapped / IdentityProviderConfigured) lets the
// access-matrix UI render a status column without conditional logic
// against the perOrgRealm sub-status struct. Mirrors iacBootstrapCondition.
func perOrgRealmCondition(s orgapi.PerOrgRealmStatus) orgapi.Condition {
	now := metav1.NewTime(time.Now())
	switch s.State {
	case "Ready":
		return orgapi.Condition{
			Type:               "PerOrgRealmProvisioned",
			Status:             "True",
			Reason:             "RealmReady",
			Message:            "per-Org Keycloak realm provisioned: " + s.RealmName,
			LastTransitionTime: now,
		}
	case "Failed":
		return orgapi.Condition{
			Type:               "PerOrgRealmProvisioned",
			Status:             "False",
			Reason:             "RealmFailed",
			Message:            s.LastError,
			LastTransitionTime: now,
		}
	case "Disabled":
		return orgapi.Condition{
			Type:               "PerOrgRealmProvisioned",
			Status:             "False",
			Reason:             "RealmDisabled",
			Message:            "per-Org Keycloak realm auto-wiring disabled",
			LastTransitionTime: now,
		}
	default:
		return orgapi.Condition{
			Type:               "PerOrgRealmProvisioned",
			Status:             "Unknown",
			Reason:             "RealmPending",
			Message:            "per-Org realm state " + s.State,
			LastTransitionTime: now,
		}
	}
}

// RealmProfileAnnotation is an Organization's request for a realm profile,
// set by the product registration that needs one: its value names the
// profile (open-banking asks for the realm profile of the Keycloak chart's
// keycloak.fapi block). While the annotation is present the controller applies
// that profile to the Organization's realm on every reconcile, so a realm
// that drifts from it is corrected; an Organization without the annotation
// keeps its realm untouched by this step.
const RealmProfileAnnotation = "orgs.openova.io/realm-profile"

const (
	// realmProfileNamespace and realmProfileConfigMapPrefix locate the
	// profile: the ConfigMap realm-profile-<name> that the Keycloak chart
	// renders in its own namespace (platform/keycloak/chart/templates/
	// fapi-realm-profile.yaml). The controller may read it through the Role
	// of products/catalyst/chart/templates/controllers/
	// organization-controller-realm-profile-role.yaml.
	realmProfileNamespace       = "keycloak"
	realmProfileConfigMapPrefix = "realm-profile-"

	// realmProfileConditionType is the Organization's condition for the step.
	realmProfileConditionType = "RealmProfileApplied"

	// The failures the step reports on the Organization: fixed sentences,
	// since the error itself names the Keycloak answer and goes to the log.
	realmProfileUnreadable = "the realm profile the Organization asks for cannot be read: see the controller log"
	realmProfileRefused    = "Keycloak refused the realm profile: see the controller log"
	consentStepUnreadable  = "the open-banking release of the Organization cannot be read: see the controller log"
)

// IdentitySchemeAnnotation names, on an Organization that asks for the
// open-banking realm profile, the scheme under which the Organization's ledger
// resolves the user name of its realm to a customer. The ledger's adapter
// defines the schemes it knows (products/fingate/api/ledger/v1/ledger.proto,
// ResolveCustomer), so no other object of the platform holds the value and
// none is assumed for it.
const IdentitySchemeAnnotation = "orgs.openova.io/identity-scheme"

const (
	// consentAuthenticator is the consent step of the profile's browser flow;
	// consentAuthzURL and consentIdentityScheme are the keys of its
	// configuration (platform/keycloak/extensions/fapi-consent,
	// ConsentSettings.java).
	consentAuthenticator  = "fapi-consent"
	consentAuthzURL       = "authz-url"
	consentIdentityScheme = "identity-scheme"

	// fingateChart is the chart whose release serves the authorisation API the
	// consent step dials, on fingateAuthzPort of the Service named as the
	// release (products/fingate/chart/templates/workload.yaml). Its serving
	// certificate carries the name <release>.<namespace>.svc.
	fingateChart     = "bp-fingate"
	fingateAuthzPort = "8081"
)

// flowRequirements are the requirements Keycloak accepts for a flow step.
var flowRequirements = map[string]bool{"REQUIRED": true, "ALTERNATIVE": true, "DISABLED": true, "CONDITIONAL": true}

// reconcileRealmProfile applies the realm profile the Organization asks for
// to its realm. asked is false, and nothing is read or written, when the
// Organization carries no RealmProfileAnnotation. A non-empty failure is the
// message of a failed reconcile: the profile cannot be read or Keycloak
// refused it. With per-Organization realms disabled the step reports
// RealmDisabled and the reconcile goes on. The consent step of the profile's
// flow is configured for this Organization; while its address or its scheme is
// not known the rest of the profile is applied and the step reports
// ConsentStepNotConfigured, since a login that carries a consent is denied.
func (r *Reconciler) reconcileRealmProfile(ctx context.Context, org *orgapi.Organization, realm string) (cond orgapi.Condition, asked bool, failure string) {
	name, asked := org.Annotations[RealmProfileAnnotation]
	if !asked {
		return orgapi.Condition{}, false, ""
	}
	if !r.PerOrgRealmEnabled {
		return realmProfileCondition("False", "RealmDisabled",
			"the Organization asks for a realm profile, but per-Organization realms are disabled in this controller"), true, ""
	}
	p, err := r.loadRealmProfile(ctx, name)
	if err != nil {
		r.Log.Error(err, "realm profile not read", "organization", org.Name, "profile", name)
		return orgapi.Condition{}, true, realmProfileUnreadable
	}
	missing := ""
	if hasStep(p.BrowserFlow.Steps, consentAuthenticator) {
		var config map[string]string
		if config, missing, err = r.consentStepConfig(ctx, org); err != nil {
			r.Log.Error(err, "consent step not configured", "organization", org.Name, "profile", name)
			return orgapi.Condition{}, true, consentStepUnreadable
		}
		p.BrowserFlow.Steps = configureStep(p.BrowserFlow.Steps, consentAuthenticator, config)
	}
	if err := r.Keycloak.ApplyRealmProfile(ctx, realm, p); err != nil {
		r.Log.Error(err, "realm profile not applied", "organization", org.Name, "profile", name, "realm", realm)
		return orgapi.Condition{}, true, realmProfileRefused
	}
	if missing != "" {
		return realmProfileCondition("False", "ConsentStepNotConfigured",
			"the realm "+realm+" holds the realm profile "+name+", but its consent step is not configured: "+missing), true, ""
	}
	return realmProfileCondition("True", "ProfileApplied", "the realm "+realm+" holds the realm profile "+name), true, ""
}

// consentStepConfig is the configuration of the consent step for the
// Organization: the address of its own authorisation API and its identity
// scheme. missing says in words which of the two is not known yet; the
// configuration is then nil.
func (r *Reconciler) consentStepConfig(ctx context.Context, org *orgapi.Organization) (config map[string]string, missing string, err error) {
	scheme := strings.TrimSpace(org.Annotations[IdentitySchemeAnnotation])
	if scheme == "" {
		return nil, "the Organization has no annotation " + IdentitySchemeAnnotation, nil
	}
	releases := &unstructured.UnstructuredList{}
	releases.SetGroupVersionKind(helmReleaseGVK.GroupVersion().WithKind(helmReleaseGVK.Kind + "List"))
	if err := r.List(ctx, releases, client.InNamespace(org.Spec.Slug)); err != nil {
		return nil, "", fmt.Errorf("list the HelmReleases of %s: %w", org.Spec.Slug, err)
	}
	var addresses []string
	for i := range releases.Items {
		if chart, _, _ := unstructured.NestedString(releases.Items[i].Object, "spec", "chart", "spec", "chart"); chart != fingateChart {
			continue
		}
		// Flux records the name Helm gave the release: it shortens a long one.
		history, _, _ := unstructured.NestedSlice(releases.Items[i].Object, "status", "history")
		if len(history) == 0 {
			continue
		}
		latest, _ := history[0].(map[string]any)
		name, _ := latest["name"].(string)
		namespace, _ := latest["namespace"].(string)
		if name != "" && namespace != "" {
			addresses = append(addresses, "https://"+name+"."+namespace+".svc:"+fingateAuthzPort)
		}
	}
	switch len(addresses) {
	case 0:
		return nil, "no release of " + fingateChart + " is installed in " + org.Spec.Slug, nil
	case 1:
		return map[string]string{consentAuthzURL: addresses[0], consentIdentityScheme: scheme}, "", nil
	}
	return nil, fmt.Sprintf("%s holds %d releases of %s, one is expected", org.Spec.Slug, len(addresses), fingateChart), nil
}

// hasStep reports whether the steps hold the authenticator, at any depth.
func hasStep(steps []KCFlowStep, authenticator string) bool {
	return slices.ContainsFunc(steps, func(s KCFlowStep) bool {
		return s.Authenticator == authenticator || hasStep(s.Steps, authenticator)
	})
}

// configureStep returns the steps with config on each step of the
// authenticator, at every depth.
func configureStep(steps []KCFlowStep, authenticator string, config map[string]string) []KCFlowStep {
	out := slices.Clone(steps)
	for i := range out {
		if out[i].Authenticator == authenticator {
			out[i].Config = config
		}
		out[i].Steps = configureStep(out[i].Steps, authenticator, config)
	}
	return out
}

// loadRealmProfile reads the ConfigMap realm-profile-<name> in the keycloak
// namespace through the uncached reader: the controller may read that one
// ConfigMap, not list ConfigMaps across the cluster as a cache would.
func (r *Reconciler) loadRealmProfile(ctx context.Context, name string) (RealmProfile, error) {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return RealmProfile{}, fmt.Errorf("the realm profile name %q is not a DNS label: %s", name, strings.Join(errs, "; "))
	}
	reader := r.PodReader
	if reader == nil {
		reader = r.Client
	}
	key := client.ObjectKey{Namespace: realmProfileNamespace, Name: realmProfileConfigMapPrefix + name}
	var cm corev1.ConfigMap
	if err := reader.Get(ctx, key, &cm); err != nil {
		return RealmProfile{}, fmt.Errorf("read the ConfigMap %s: %w", key, err)
	}
	return parseRealmProfile(name, cm.Data)
}

// parseRealmProfile decodes the four keys of a realm profile ConfigMap. Each
// key must be present and hold one JSON value with no field the profile does
// not know, so a misspelt field is an error rather than a setting dropped.
func parseRealmProfile(name string, data map[string]string) (RealmProfile, error) {
	var profiles struct {
		Profiles []KCClientProfile `json:"profiles"`
	}
	var policies struct {
		Policies []KCClientPolicy `json:"policies"`
	}
	var scopes struct {
		ClientScopes []KCClientScope `json:"clientScopes"`
	}
	p := RealmProfile{Name: name}
	for _, part := range []struct {
		key  string
		into any
	}{
		{"client-profiles.json", &profiles},
		{"client-policies.json", &policies},
		{"client-scopes.json", &scopes},
		{"browser-flow.json", &p.BrowserFlow},
	} {
		raw, ok := data[part.key]
		if !ok {
			return RealmProfile{}, fmt.Errorf("the realm profile %s holds no key %s", name, part.key)
		}
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(part.into); err != nil {
			return RealmProfile{}, fmt.Errorf("the realm profile %s: %s: %w", name, part.key, err)
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return RealmProfile{}, fmt.Errorf("the realm profile %s: %s holds more than one JSON value", name, part.key)
		}
	}
	if profiles.Profiles == nil {
		return RealmProfile{}, fmt.Errorf("the realm profile %s: client-profiles.json holds no list profiles", name)
	}
	if policies.Policies == nil {
		return RealmProfile{}, fmt.Errorf("the realm profile %s: client-policies.json holds no list policies", name)
	}
	if scopes.ClientScopes == nil {
		return RealmProfile{}, fmt.Errorf("the realm profile %s: client-scopes.json holds no list clientScopes", name)
	}
	if err := validateFlow(p.BrowserFlow); err != nil {
		return RealmProfile{}, fmt.Errorf("the realm profile %s: browser-flow.json: %w", name, err)
	}
	p.ClientProfiles = profiles.Profiles
	p.ClientPolicies = policies.Policies
	p.ClientScopes = scopes.ClientScopes
	return p, nil
}

// validateFlow refuses a browser flow Keycloak would refuse, or one that
// would leave the realm without a way to sign in: no alias, the alias of the
// built-in flow "browser" (the controller binds that flow while it replaces
// the profile's, and Keycloak keeps it), no steps, or an alias used twice
// (Keycloak names every flow of a realm, a sub-flow too, by a unique alias).
func validateFlow(f KCFlow) error {
	switch {
	case f.Alias == "":
		return errors.New("the flow has no alias")
	case f.Alias == "browser":
		return errors.New(`the flow alias "browser" is Keycloak's built-in browser flow`)
	case len(f.Steps) == 0:
		return fmt.Errorf("the flow %q has no steps", f.Alias)
	}
	return validateSteps(f.Alias, f.Steps, map[string]bool{f.Alias: true, "browser": true})
}

// validateSteps checks each step: it names exactly one of a sub-flow and an
// authenticator, its requirement is one Keycloak accepts, only a sub-flow has
// steps of its own, and a sub-flow's alias is not one of the aliases used.
func validateSteps(parent string, steps []KCFlowStep, aliases map[string]bool) error {
	for i, s := range steps {
		if (s.Flow == "") == (s.Authenticator == "") {
			named := "both"
			if s.Flow == "" {
				named = "neither"
			}
			return fmt.Errorf("step %d of %q names %s: a step names exactly one of flow and authenticator", i+1, parent, named)
		}
		if !flowRequirements[s.Requirement] {
			return fmt.Errorf("step %d of %q has the requirement %q, not one of REQUIRED, ALTERNATIVE, DISABLED, CONDITIONAL",
				i+1, parent, s.Requirement)
		}
		if s.Flow == "" {
			if len(s.Steps) > 0 {
				return fmt.Errorf("step %d of %q is the authenticator %q and has steps: only a flow has steps", i+1, parent, s.Authenticator)
			}
			continue
		}
		if aliases[s.Flow] {
			return fmt.Errorf("step %d of %q is the flow %q, an alias already used", i+1, parent, s.Flow)
		}
		aliases[s.Flow] = true
		if err := validateSteps(s.Flow, s.Steps, aliases); err != nil {
			return err
		}
	}
	return nil
}

// realmProfileCondition renders the Organization's RealmProfileApplied
// condition.
func realmProfileCondition(status, reason, message string) orgapi.Condition {
	return orgapi.Condition{
		Type:               realmProfileConditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.NewTime(time.Now()),
	}
}

// withRealmProfileCondition appends the RealmProfileApplied condition only
// when the Organization asks for a realm profile: every other Organization's
// conditions stay as they were.
func withRealmProfileCondition(conds []orgapi.Condition, cond orgapi.Condition, asked bool) []orgapi.Condition {
	if !asked {
		return conds
	}
	return append(conds, cond)
}
