package audit

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	grantTierLabel = "catalyst.openova.io/tier"
	scopeKeyApp    = "openova.io/application"
)

// GrantRecord returns the record of a change of a UserAccess: whose right
// it is and what it gives. The caller adds who changed it and where.
func GrantRecord(auditType string, grant *unstructured.Unstructured) Event {
	ev := Event{
		AuditType:     auditType,
		Tier:          strings.ToLower(strings.TrimSpace(grant.GetLabels()[grantTierLabel])),
		UserAccessRef: grant.GetName(),
	}
	subject, _, _ := unstructured.NestedString(grant.Object, "spec", "user", "keycloakSubject")
	if ev.TargetUser = strings.TrimSpace(subject); ev.TargetUser == "" {
		groups, _, _ := unstructured.NestedStringSlice(grant.Object, "spec", "user", "keycloakGroups")
		ev.TargetUser = strings.Join(groups, ", ")
	}
	for _, s := range grantPairs(grant, "scopes", "key", "value") {
		ev.Scopes = append(ev.Scopes, EventScope{Key: s[0], Value: s[1]})
	}
	apps := grantPairs(grant, "applications", "app", "role")
	roles := make([]string, 0, len(apps))
	for _, a := range apps {
		ev.Scopes = append(ev.Scopes, EventScope{Key: scopeKeyApp, Value: a[0]})
		roles = append(roles, a[0]+"="+a[1])
	}
	if len(apps) == 1 && ev.Tier == "" {
		ev.Tier = apps[0][1]
	}
	if len(ev.Scopes) == 1 && ev.Scopes[0].Key == scopeKeyApp && ev.Scopes[0].Value != "*" {
		ev.TargetApplication = ev.Scopes[0].Value
	}
	ev.Detail = fmt.Sprintf("%s UserAccess %s", strings.TrimPrefix(auditType, "rbac-grant-"), ev.UserAccessRef)
	if len(roles) > 0 {
		ev.Detail += " (" + strings.Join(roles, ", ") + ")"
	}
	return ev
}

// grantPairs reads two string fields of each entry of the list spec.<list>.
func grantPairs(grant *unstructured.Unstructured, list, first, second string) [][2]string {
	raw, _, _ := unstructured.NestedSlice(grant.Object, "spec", list)
	out := make([][2]string, 0, len(raw))
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			a, _ := m[first].(string)
			b, _ := m[second].(string)
			out = append(out, [2]string{strings.TrimSpace(a), strings.TrimSpace(b)})
		}
	}
	return out
}

// RecordAssignment publishes the records of one outcome of the assign
// route. base carries the target, the tier and the scopes.
//
//   - applied=created  → AuditTypeRBACGrantCreated
//   - applied=updated  → AuditTypeRBACGrantUpdated  (+ AuditTypeRBACTierChanged if tier moved)
//   - applied=no-op    → no event (no state change)
//
// Splitting tier-changed from grant-updated lets the audit-trail UI
// render a distinct rotation pill without scanning Detail. Both events
// share the same target identity / scopes so consumers can correlate
// them.
func (b *Bus) RecordAssignment(ctx context.Context, applied string, base Event, prevTier string) {
	ev := base
	switch applied {
	case "created":
		ev.AuditType = AuditTypeRBACGrantCreated
		ev.Detail = fmt.Sprintf("granted %s tier on UserAccess %s", base.Tier, base.UserAccessRef)
		b.Publish(ctx, ev)
	case "updated":
		ev.AuditType = AuditTypeRBACGrantUpdated
		ev.PreviousTier = strings.ToLower(strings.TrimSpace(prevTier))
		ev.Detail = fmt.Sprintf("rotated UserAccess %s to %s tier", base.UserAccessRef, base.Tier)
		b.Publish(ctx, ev)
		if ev.PreviousTier != "" && ev.PreviousTier != base.Tier {
			ev.AuditType = AuditTypeRBACTierChanged
			ev.Detail = fmt.Sprintf("tier rotated %s → %s on UserAccess %s",
				ev.PreviousTier, base.Tier, base.UserAccessRef)
			b.Publish(ctx, ev)
		}
	}
}
