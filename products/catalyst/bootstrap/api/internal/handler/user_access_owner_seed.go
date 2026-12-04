// user_access_owner_seed.go — auto-seed the owner's UserAccess grant on
// chroot at handover (DoD gate D21).
//
// D21 (docs/SOVEREIGN-MULTI-REGION-DOD.md):
//
//	"Sovereign Console /users MUST list the operator who completed
//	 PIN-login as tier=owner with their email."
//
// Verified on t132 (2026-05-16) that a fresh Sovereign returns
// `{"items":[]}` from /admin/user-access — Keycloak group membership in
// `sovereign-admins` is established by the handover flow, but no
// UserAccess grant exists for the operator, so the /users page is empty.
//
// This helper closes the gap: after the handover, and at catalyst-api's
// start (cmd/api runBakeTimeOwnerSeed), it commits the owner's grant
// clusters/<fqdn>/intent/access/<name>.yaml (package intent, CTL-210).
// Flux applies it and the useraccess-controller binds it, so the
// operator surfaces in /users as the canonical owner-tier identity.
//
// # Architect-first
//
// The grant's shape mirrors `userAccessToUnstructured` in user_access.go
// — same group/version/kind, same `spec.user`, `spec.sovereignRef` keys,
// committed through the same intent.CreateAccess as `CreateUserAccess`.
// The grant's owner-tier hint is stamped via the
// `catalyst.openova.io/user-email` annotation, matching the read
// pattern at rbac_matrix.go:309-315 (rbacAssignReadEmailHint).
//
// # Tier mapping
//
// The 5-tier RBAC model (rbac_matrix.go:282 canonicalTierOrder) places
// `owner` at level 50; the grant binds the owner-tier ClusterRole
// through spec.tierRoleRef (see buildOwnerUserAccessUnstructured).
// The /rbac/assign path remains the canonical way to bind a tier; this
// helper is just enough to make the operator visible in /users on first
// handover.
//
// # Idempotency
//
// Multiple handovers of the same operator (e.g. re-handover after a
// browser session expires) MUST NOT error. A grant of that name that
// has its file, or runs, is folded to a nil return: the helper is safe
// to call on every handover and at every start.
//
// # Best-effort
//
// If the access routes' dependencies are not ready (the informer cache
// has not synced, Git is unreachable), the helper returns the error.
// The caller MUST log and continue — the operator's session is more
// important than this grant, and D21 is satisfied on the next try.
package handler

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// userAccessOwnerEmailAnnotation is the canonical key the rbac_matrix
// reader (rbac_matrix.go:309-315) looks up to surface a UserAccess CR's
// human-readable email on the /users page.
const userAccessOwnerEmailAnnotation = "catalyst.openova.io/user-email"

// userAccessOwnerNamePrefix is the deterministic name prefix for the
// auto-seeded owner grant. The full name is
// `useraccess-owner-<sanitized-email>` truncated to RFC 1123's 63-char
// limit.
const userAccessOwnerNamePrefix = "useraccess-owner-"

// EnsureOwnerUserAccess commits an owner-tier UserAccess grant for the
// operator who completed PIN-login + handover, if none exists yet.
// deps gives the access routes' dependencies (intent.AccessReady); the
// grant is committed for sovereignFQDN, which must be the Sovereign
// this catalyst-api commits for. Idempotent: a grant of that name with
// a file, or running, is a nil return.
//
// The grant (cluster-scoped, Refs #4773, so that the owner-tier
// ClusterRoleBinding the controller emits can be owned by it):
//
//	apiVersion: access.openova.io/v1alpha1
//	kind: UserAccess
//	metadata:
//	  name: useraccess-owner-<sanitized-email>
//	  annotations:
//	    catalyst.openova.io/user-email: <email>
//	spec:
//	  user:
//	    keycloakSubject: <email>        # realm uses email-as-username
//	  sovereignRef: <fqdn-first-label>  # rbacAssignSlug-equivalent
//	  tierRoleRef: openova:tier-owner
//
// Per docs/INVIOLABLE-PRINCIPLES.md #10 (credential hygiene) the
// operator's email is logged at Info, never the JWT contents.
func EnsureOwnerUserAccess(ctx context.Context, deps func(context.Context) (intent.Deps, error), email, sovereignFQDN string) error {
	email = strings.TrimSpace(email)
	if email == "" {
		return fmt.Errorf("EnsureOwnerUserAccess: email is required")
	}
	d, err := intent.AccessReady(ctx, deps, sovereignFQDN)
	if err != nil {
		return fmt.Errorf("EnsureOwnerUserAccess: %w", err)
	}
	name := ownerUserAccessName(email)
	obj := buildOwnerUserAccessUnstructured(name, email, rbacAssignSlug(sovereignFQDN))
	_, err = intent.CreateAccess(ctx, d, obj, gitwrite.Identity{}, gitwrite.ViaController)
	if gitwrite.IsConflict(err) || errors.Is(err, intent.ErrAccessExists) {
		// Re-handover for the same operator: nothing to do.
		return nil
	}
	if err != nil {
		return fmt.Errorf("commit owner UserAccess %q: %w", name, err)
	}
	return nil
}

// ownerUserAccessName builds the deterministic owner-CR name. The full
// pattern is `useraccess-owner-<sanitized-email>` truncated to 63 chars
// per RFC 1123 (the apiserver rejects longer names with a 422). The
// sanitized email is lowercase alphanumeric + hyphens, hyphen-trimmed
// at both ends (sanitizeK8sNameSegment from rbac_assign.go:936-951).
func ownerUserAccessName(email string) string {
	lower := strings.ToLower(strings.TrimSpace(email))
	// Translate the structural separators into hyphens BEFORE
	// sanitizeK8sNameSegment strips them — otherwise
	// `emrah.baysal@openova.io` collapses to `emrahbaysalopenovaio`
	// and loses every token boundary that makes the resulting CR name
	// human-scannable.
	lower = strings.ReplaceAll(lower, "@", "-at-")
	lower = strings.ReplaceAll(lower, ".", "-")
	emailSegment := sanitizeK8sNameSegment(lower)
	full := userAccessOwnerNamePrefix + emailSegment
	if len(full) > 63 {
		full = full[:63]
	}
	// After truncation a trailing hyphen is illegal; trim any.
	full = strings.TrimRight(full, "-")
	if full == strings.TrimRight(userAccessOwnerNamePrefix, "-") {
		// Pathological: email sanitized to empty string. Fall back to a
		// stable literal so the CR still gets created (matches the
		// `sanitizeK8sNameSegment → "user"` fallback in rbacAssignName).
		full = userAccessOwnerNamePrefix + "operator"
	}
	return full
}

// buildOwnerUserAccessUnstructured composes the owner's grant as it is
// committed. Shape mirrors userAccessToUnstructured so the
// useraccess-controller reconciles it without surprise.
func buildOwnerUserAccessUnstructured(name, email, sovereignRef string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(userAccessGroup + "/" + userAccessVersion)
	obj.SetKind("UserAccess")
	obj.SetName(name)
	obj.SetAnnotations(map[string]string{
		userAccessOwnerEmailAnnotation: email,
	})

	spec := map[string]any{
		"user": map[string]any{
			// Keycloak issues subjects equal to the email when the realm
			// uses email-as-username, which is the default for
			// OpenOva-shipped Sovereigns (see user_access.go:103-105).
			"keycloakSubject": email,
		},
		"sovereignRef": sovereignRef,
		// D21 fix on t135 2026-05-17: the prior seed used
		// applications=[{app:"*", role:"admin"}] but the XRD schema
		// rejects `app: "*"` (pattern `^[a-z0-9][a-z0-9-]{0,62}$`).
		// `tierRoleRef` is the canonical owner-tier semantic per
		// platform/crossplane-claims/chart/templates/xrds/useraccess.yaml
		// — when set, the useraccess-controller binds the named
		// ClusterRole on the target via RoleBinding/ClusterRoleBinding.
		// `openova:tier-owner` is the canonical owner-tier ClusterRole
		// shipped by EPIC-3 (#1098) slice T1's tier-clusterroles.yaml.
		// Documented at user_access_owner_seed.go:103-104 as the right
		// way to grant owner-tier without per-app entries.
		"tierRoleRef": "openova:tier-owner",
		// applications[] intentionally omitted — XRD pattern rejects
		// `app: "*"`. tierRoleRef provides the owner-tier semantic
		// directly; useraccess-controller binds openova:tier-owner
		// ClusterRole + the operator's Keycloak subject via
		// ClusterRoleBinding (since `scopes` is also empty/cluster-wide).
	}
	_ = unstructured.SetNestedMap(obj.Object, spec, "spec")
	return obj
}
