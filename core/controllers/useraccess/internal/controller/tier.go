// tier.go — slice T3 (developer scope auto-injection — generic,
// annotation-driven) + the scaffolding the C5-followup tier-aware
// emission path consumes.
//
// Generic auto-injection contract (the why):
//
//   Slice T1 (#1142) ships 5 tier ClusterRoles
//   `openova:tier-{viewer,developer,operator,admin,owner}`. Each
//   carries a `catalyst.openova.io/enforced-scopes` annotation —
//   JSON-encoded list of `{key, value}` rows — populated from
//   `.Values.tierActions[<tier>].enforcedScopes` in the chart. Today
//   only the developer tier ships with enforced scopes
//   (`openova.io/env-type=dev`); future tiers can add their own without
//   any controller change. The reconciler MUST be generic — it reads
//   the annotation, never hardcodes a tier-specific scope.
//
//   For each UserAccess CR:
//     1. Resolve tier from the canonical label
//        `catalyst.openova.io/tier=<tier>`. No label = no tier path.
//     2. Look up `openova:tier-<tier>` ClusterRole. NotFound = surface
//        TierResolved=False/TierClusterRoleNotFound and stop.
//     3. Read `catalyst.openova.io/enforced-scopes` annotation. Empty
//        or missing = nothing enforced (still surfaces
//        EnforcedScopeApplied=True with reason AlreadyPresent).
//     4. Compare to spec.scopes[]. The reconciler binds the grant's own
//        scopes plus the missing rows on every pass and never writes the
//        spec: its role has no write verb on useraccesses, and a grant
//        from Git has one writer of its spec, its file. Surfaces
//        EnforcedScopeApplied=True reason EnforcedBound when rows were
//        missing from the spec, AlreadyPresent when none were.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #4 the scope keys live in the
// canonical openova.io vocabulary; the controller never invents one.

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/core/controllers/internal/labels"
)

// Reasons surfaced on the new conditions. Keep stable — UI code reads
// them. Mirrors the rbacAssign* reason vocabulary in catalyst-api so
// the U7 access-matrix UI can render identical strings client-side.
const (
	condEnforcedScopeApplied = "EnforcedScopeApplied"
	condTierResolved         = "TierResolved"
	condBindingsReconciled   = "BindingsReconciled"

	reasonEnforcedBound           = "EnforcedBound"
	reasonAlreadyPresent          = "AlreadyPresent"
	reasonNoTierLabel             = "NoTierLabel"
	reasonTierClusterRoleNotFound = "TierClusterRoleNotFound"
	reasonTierResolved            = "TierResolved"
	reasonBindingsReconciledOK    = "Reconciled"
	reasonLegacyApplicationsPath  = "LegacyApplicationsPath"
	reasonTierPathPreferred       = "TierPathPreferred"
)

// tierAutoInjectResult captures what the enforced-scope pass decided.
// It writes nothing: the reconciler binds CombinedScopes and surfaces
// the decision via a Condition.
type tierAutoInjectResult struct {
	// Tier resolved from the CR label, lowercased+trimmed. Empty when
	// the CR carries no tier label.
	Tier string

	// TierClusterRoleFound reports whether the lookup of
	// `openova:tier-<tier>` succeeded. False = surface
	// TierResolved=False/TierClusterRoleNotFound.
	TierClusterRoleFound bool

	// Enforced is the canonical (sorted, de-duped) scope set the tier
	// ClusterRole pins via the `catalyst.openova.io/enforced-scopes`
	// annotation.
	Enforced []labels.Scope

	// Added is the subset of Enforced that the CR's spec.scopes is
	// missing. Empty when AlreadyPresent.
	Added []labels.Scope

	// CombinedScopes is the grant's own scopes plus Added: the set the
	// binding-emission step binds, for every grant.
	CombinedScopes []labels.Scope
}

// reconcileTierAutoInject implements slice T3 — generic, annotation-
// driven enforcement of tier-required scopes on a UserAccess CR.
//
// Returns the decision (which the reconciler maps to the
// EnforcedScopeApplied + TierResolved Conditions and binds through
// CombinedScopes) and any error from the lookup. It makes no apiserver
// write.
func (r *UserAccessReconciler) reconcileTierAutoInject(
	ctx context.Context,
	spec UserAccessSpec,
) (tierAutoInjectResult, error) {
	res := tierAutoInjectResult{
		Tier:           strings.ToLower(strings.TrimSpace(spec.Tier)),
		CombinedScopes: append([]labels.Scope(nil), spec.Scopes...),
	}
	if res.Tier == "" {
		return res, nil
	}

	// Look up the tier ClusterRole. Use a typed Get because rbacv1 is
	// already in the scheme via SetupWithManager (the controller Owns
	// RoleBinding + ClusterRoleBinding).
	cr := &rbacv1.ClusterRole{}
	name := TierClusterRolePrefix + res.Tier
	if err := r.Client.Get(ctx, types.NamespacedName{Name: name}, cr); err != nil {
		if apierrors.IsNotFound(err) {
			// Tier ClusterRole missing — surface a Condition rather
			// than fail the whole reconcile. T1 should have shipped
			// it; if absent, this CR is on a Sovereign that hasn't
			// rolled the tier ClusterRoles yet.
			return res, nil
		}
		return res, fmt.Errorf("get tier clusterrole %q: %w", name, err)
	}
	res.TierClusterRoleFound = true

	// Read the enforced-scopes annotation. Empty / missing → nothing
	// enforced (the AlreadyPresent path runs since 0 ⊆ any).
	raw := cr.Annotations[AnnotationEnforcedScopes]
	enforced, err := parseEnforcedScopesAnnotation(raw)
	if err != nil {
		return res, fmt.Errorf("parse enforced-scopes annotation on %q: %w", name, err)
	}
	res.Enforced = enforced

	// Compute the missing set.
	have := make(map[string]struct{}, len(spec.Scopes))
	for _, s := range spec.Scopes {
		have[scopeKey(s)] = struct{}{}
	}
	for _, s := range enforced {
		if _, ok := have[scopeKey(s)]; !ok {
			res.Added = append(res.Added, s)
		}
	}

	// Combined scopes (the grant's own + the missing enforced rows). The
	// spec is never written: the controller's role has no write verb on
	// useraccesses, and a grant from Git has one writer of its spec, its
	// file. A refused write used to leave a grant with its own scopes
	// only, and empty scopes bind the tier's ClusterRole cluster-wide.
	res.CombinedScopes = append(res.CombinedScopes, res.Added...)
	return res, nil
}

// parseEnforcedScopesAnnotation parses the JSON-encoded list of
// `{key, value}` rows. Tolerant of leading/trailing whitespace and the
// empty-string case (returns no scopes, no error). Anything else that
// doesn't unmarshal returns an error.
func parseEnforcedScopesAnnotation(raw string) ([]labels.Scope, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var rows []map[string]string
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	out := make([]labels.Scope, 0, len(rows))
	seen := map[string]struct{}{}
	for _, row := range rows {
		k := strings.TrimSpace(row["key"])
		v := strings.TrimSpace(row["value"])
		if k == "" && v == "" {
			continue
		}
		key := scopeKey(labels.Scope{Key: k, Value: v})
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, labels.Scope{Key: k, Value: v})
	}
	// Stable order — by key then value — for deterministic patches.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Value < out[j].Value
	})
	return out, nil
}

// scopeKey returns the canonical fingerprint of a scope row used for
// set-equality comparisons.
func scopeKey(s labels.Scope) string {
	return s.Key + "=" + s.Value
}

// autoInjectReason maps a tierAutoInjectResult to the Condition reason
// the reconciler posts on EnforcedScopeApplied.
func autoInjectReason(res tierAutoInjectResult) (status bool, reason, message string) {
	if res.Tier == "" {
		return false, reasonNoTierLabel, "CR carries no catalyst.openova.io/tier label"
	}
	if !res.TierClusterRoleFound {
		return false, reasonTierClusterRoleNotFound,
			"tier ClusterRole openova:tier-" + res.Tier + " not found on this cluster"
	}
	if len(res.Added) > 0 {
		return true, reasonEnforcedBound,
			fmt.Sprintf("%d enforced scope(s) for tier %q are bound but missing from spec.scopes; the controller does not write the spec", len(res.Added), res.Tier)
	}
	return true, reasonAlreadyPresent,
		fmt.Sprintf("all enforced scopes for tier %q already present", res.Tier)
}
