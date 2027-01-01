// per_org_realm.go - the step of the Organization's reconcile that keeps the
// Organization's own Keycloak realm (ADR-0069) and reports it on the status.
//
// The group /<slug> of the SOVEREIGN realm (EnsureGroup) says who belongs to
// the Organization at the platform. The realm <slug> is what the applications
// the Organization bought sign their users in with: the Organization's people
// have their accounts there, and an application may keep its own users beside
// them. OrganizationRealms (organization_realm.go) writes the realm piece by
// piece and reads each piece back; this file decides when it runs, with which
// people, and what the status says.
//
// Status: Ready only after the whole realm was read back as it should be. A
// peer region that has not got the registrar's secret and an account that waits
// for a person (RealmOpenError) leave it Ready, since people sign in; lastError
// names them, and the Organization is looked at again within ten minutes.
// An error fails the reconcile, which is tried again: the steps are idempotent,
// a pass over a realm that is right writes nothing. What the status says then
// depends on what was read last. A realm that was Ready stays Ready with the
// error in lastError, because an identity server that does not answer says
// nothing about the realm, and the applications take their sign-in values from a
// Ready one; the condition PerOrgRealmProvisioned is False and names the error.
// Failed is a realm that was never read Ready, one that is another
// administrator's, and a name of the platform's own.
// Disabled when PerOrgRealmEnabled is off for this installation
// (CATALYST_PER_ORG_REALM_ENABLED): applications of a customer's Organization
// then have no sign-in and say so.
//
// Finalizer: `orgs.openova.io/per-org-realm` is added before the realm is made
// and removed only after DeleteRealm succeeded, so the accounts of an
// Organization that is deleted are erased before the Organization is gone (the
// right to erasure). The finalizer alone decides that. PerOrgRealmEnabled does
// not: it stops the making and the keeping, never the removal.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// PerOrgRealmFinalizer is the K8s finalizer added to every Organization
// CR before its realm is made, so DeleteRealm runs before the CR tombstones,
// also when PerOrgRealmEnabled was turned off since. Scoped to the
// orgs.openova.io API group per
// the finalizer-naming convention, parallel to IacBootstrapFinalizer.
const PerOrgRealmFinalizer = "orgs.openova.io/per-org-realm"

// realmMessageMax holds a refusal by name for some ten people beside the accounts
// that wait.
const realmMessageMax = 4096

// realmMessage is what the status says of err, a sentence to a line. said is the
// message of the pass before: what it says of the accounts that wait for a person
// stands until a pass has counted them again. Those sentences come before any
// other where there is not room for all, and a sentence is never cut: how many are
// missing is said.
func realmMessage(err error, said string) string {
	waits := func(line string) bool {
		return strings.Contains(line, switchedOffAttribute) || strings.Contains(line, setAsideAttribute)
	}
	lines := strings.Split(err.Error(), "\n")
	if errors.As(err, &uncountedError{}) {
		for _, line := range strings.Split(said, "\n") {
			if waits(line) {
				lines = append(lines, line)
			}
		}
	}
	for i, line := range lines {
		lines[i] = truncate(line, 1024) // no sentence of this controller is as long
	}
	const more = "and %d more, which show when those above are settled"
	room := realmMessageMax - len(more)
	shown := make([]bool, len(lines))
	for _, first := range []bool{true, false} {
		for i, line := range lines {
			if size := utf8.RuneCountInString(line) + 1; waits(line) == first && size <= room {
				shown[i], room = true, room-size
			}
		}
	}
	var out []string
	for i, line := range lines {
		if shown[i] {
			out = append(out, line)
		}
	}
	if missing := len(lines) - len(out); missing > 0 {
		out = append(out, fmt.Sprintf(more, missing))
	}
	return strings.Join(out, "\n")
}

// reconcilePerOrgRealm brings the Organization's realm to its desired state and
// projects the result onto Organization.status.perOrgRealm. Returns the
// status sub-struct + a bool indicating whether the realm reconcile
// succeeded (false → the caller should fail the Reconcile so it requeues,
// since the realm is auth-critical). When the feature is disabled the
// status is State=Disabled and ok=true (a disabled feature is not a
// failure). members is the roster the realm is kept to (rosterAfter).
func (r *Reconciler) reconcilePerOrgRealm(ctx context.Context, org *orgapi.Organization, members []RealmMember) (orgapi.PerOrgRealmStatus, bool) {
	if !r.PerOrgRealmEnabled {
		return orgapi.PerOrgRealmStatus{
			State:     "Disabled",
			LastError: "per-Org Keycloak realm auto-wiring disabled in this controller deployment",
		}, true
	}

	if r.Realms == nil {
		return orgapi.PerOrgRealmStatus{
			State:     "Failed",
			LastError: "the controller has no administrator for the realms of Organizations",
		}, false
	}
	realmName, err := r.Realms.EnsureRealm(ctx, OrganizationRealm{
		Slug:        org.Spec.Slug,
		DisplayName: org.Spec.DisplayName,
		Members:     members,
		// A realm profile brings its own browser flow (reconcileRealmProfile).
		OwnSignInFlow: strings.TrimSpace(org.Annotations[RealmProfileAnnotation]) != "",
	})
	var open *RealmOpenError
	if errors.As(err, &open) && realmName != "" {
		return orgapi.PerOrgRealmStatus{RealmName: realmName, State: "Ready", LastError: realmMessage(err, "")}, true
	}
	if err != nil {
		// Keep any prior realmName on the CR so the operator console
		// can still deep-link even when the controller is mid-flight.
		last := org.Status.PerOrgRealm
		state := "Failed"
		if last.State == "Ready" && last.RealmName == org.Spec.Slug &&
			!errors.Is(err, errRealmNotOurs) && !errors.Is(err, errReservedRealm) {
			state = "Ready"
		}
		return orgapi.PerOrgRealmStatus{RealmName: last.RealmName, State: state, LastError: realmMessage(err, last.LastError)}, false
	}
	return orgapi.PerOrgRealmStatus{
		RealmName: realmName,
		State:     "Ready",
	}, true
}

// rosterAfter is the roster the realm is kept to when the group step before it
// answered groupErr. Whoever left the Organization's roster is missing here in
// every case, so a refusal of one person holds nobody else's removal.
//
//   - An address the Sovereign's realm has not proven is flagged
//     (RealmMember.Unproven): whoever typed it in there would otherwise be
//     linked to this person's account, so the account goes until the address is
//     settled. The person stays on the roster: an empty roster means that the
//     Organization names no owner, and nothing else.
//   - Any other refusal leaves the person as they are (RealmMember.Held). One
//     that names no person means that nobody was looked at: all are held.
func rosterAfter(members []RealmMember, groupErr error) []RealmMember {
	if groupErr == nil {
		return members
	}
	refusals := []error{groupErr}
	if joined, ok := groupErr.(interface{ Unwrap() []error }); ok {
		refusals = joined.Unwrap()
	}
	all, unproven, held := false, map[string]bool{}, map[string]bool{}
	for _, err := range refusals {
		var one *accountError
		switch {
		case !errors.As(err, &one):
			all = true
		case errors.Is(err, errAddressNotProven):
			unproven[one.Email] = true
		default:
			held[one.Email] = true
		}
	}
	out := make([]RealmMember, 0, len(members))
	for _, m := range members {
		m.Unproven = unproven[m.Email]
		m.Held = !m.Unproven && (all || held[m.Email])
		out = append(out, m)
	}
	return out
}

// teardownPerOrgRealm runs OrganizationRealms.DeleteRealm when the Organization is
// being deleted. Returns the error so the finalizer flow can requeue on
// failure; nil means the finalizer can be removed. Absent-as-success is
// handled by DeleteRealm itself. It is called for an Organization that carries
// the finalizer and does not ask PerOrgRealmEnabled: a realm that was made
// holds people's accounts whatever the switch says today.
func (r *Reconciler) teardownPerOrgRealm(ctx context.Context, org *orgapi.Organization) error {
	if org.Spec.Slug == "" {
		// Defensive: Reconcile enforces metadata.name == slug, but guard
		// against a malformed CR tripping the DeleteRealm empty-slug path.
		return nil
	}
	if r.Realms == nil {
		return errors.New("the controller has no administrator for the realms of Organizations")
	}
	return r.Realms.DeleteRealm(ctx, org.Spec.Slug)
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

// realmFailedCondition is PerOrgRealmProvisioned of a pass whose realm step
// failed, also where the status keeps the realm Ready.
func realmFailedCondition(s orgapi.PerOrgRealmStatus) orgapi.Condition {
	s.State = "Failed"
	return perOrgRealmCondition(s)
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
		message := "per-Org Keycloak realm provisioned: " + s.RealmName
		if s.LastError != "" {
			message += "; " + s.LastError
		}
		return orgapi.Condition{
			Type:               "PerOrgRealmProvisioned",
			Status:             "True",
			Reason:             "RealmReady",
			Message:            message,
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
)

// flowRequirements are the requirements Keycloak accepts for a flow step.
var flowRequirements = map[string]bool{"REQUIRED": true, "ALTERNATIVE": true, "DISABLED": true, "CONDITIONAL": true}

// reconcileRealmProfile applies the realm profile the Organization asks for
// to its realm. asked is false, and nothing is read or written, when the
// Organization carries no RealmProfileAnnotation. A non-empty failure is the
// message of a failed reconcile: the profile cannot be read or Keycloak
// refused it. With per-Organization realms disabled the step reports
// RealmDisabled and the reconcile goes on.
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
	if err := r.Realms.ApplyRealmProfile(ctx, realm, p); err != nil {
		r.Log.Error(err, "realm profile not applied", "organization", org.Name, "profile", name, "realm", realm)
		return orgapi.Condition{}, true, realmProfileRefused
	}
	return realmProfileCondition("True", "ProfileApplied", "the realm "+realm+" holds the realm profile "+name), true, ""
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

// parseRealmProfile decodes the three keys of a realm profile ConfigMap. Each
// key must be present and hold one JSON value with no field the profile does
// not know, so a misspelt field is an error rather than a setting dropped.
func parseRealmProfile(name string, data map[string]string) (RealmProfile, error) {
	var profiles struct {
		Profiles []KCClientProfile `json:"profiles"`
	}
	var policies struct {
		Policies []KCClientPolicy `json:"policies"`
	}
	p := RealmProfile{Name: name}
	for _, part := range []struct {
		key  string
		into any
	}{
		{"client-profiles.json", &profiles},
		{"client-policies.json", &policies},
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
	if err := validateFlow(p.BrowserFlow); err != nil {
		return RealmProfile{}, fmt.Errorf("the realm profile %s: browser-flow.json: %w", name, err)
	}
	p.ClientProfiles = profiles.Profiles
	p.ClientPolicies = policies.Policies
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
