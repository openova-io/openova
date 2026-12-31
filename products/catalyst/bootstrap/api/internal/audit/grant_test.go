package audit

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestGrantRecordNamesTheTargetAndWhatTheGrantGives(t *testing.T) {
	grant := func(tier string, spec map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		u.SetName("g1")
		if tier != "" {
			u.SetLabels(map[string]string{grantTierLabel: tier})
		}
		return u
	}
	app := func(name, role string) any { return map[string]any{"app": name, "role": role} }
	subject := map[string]any{"keycloakSubject": " alice "}

	for name, tc := range map[string]struct {
		grant *unstructured.Unstructured
		want  Event
	}{
		"one application gives its role as the tier": {
			grant("", map[string]any{"user": subject, "applications": []any{app("wordpress", "editor")}}),
			Event{TargetUser: "alice", Tier: "editor", TargetApplication: "wordpress",
				Scopes: []EventScope{{Key: scopeKeyApp, Value: "wordpress"}}, Detail: "deleted UserAccess g1 (wordpress=editor)"},
		},
		"several applications each keep their role": {
			grant("", map[string]any{"user": subject, "applications": []any{app("a", "admin"), app("b", "viewer")}}),
			Event{TargetUser: "alice", Scopes: []EventScope{{Key: scopeKeyApp, Value: "a"}, {Key: scopeKeyApp, Value: "b"}},
				Detail: "deleted UserAccess g1 (a=admin, b=viewer)"},
		},
		"a grant of the assign route has a tier and scopes": {
			grant("Admin", map[string]any{"user": subject, "scopes": []any{map[string]any{"key": "openova.io/env-type", "value": "prod"}}}),
			Event{TargetUser: "alice", Tier: "admin", Scopes: []EventScope{{Key: "openova.io/env-type", Value: "prod"}},
				Detail: "deleted UserAccess g1"},
		},
		"a grant to groups, over all applications": {
			grant("", map[string]any{"user": map[string]any{"keycloakGroups": []any{"ops", "dev"}}, "applications": []any{app("*", "viewer")}}),
			Event{TargetUser: "ops, dev", Tier: "viewer", Scopes: []EventScope{{Key: scopeKeyApp, Value: "*"}},
				Detail: "deleted UserAccess g1 (*=viewer)"},
		},
		"a grant of which only the name is known": {
			grant("", map[string]any{}),
			Event{Detail: "deleted UserAccess g1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			tc.want.AuditType, tc.want.UserAccessRef = AuditTypeRBACGrantDeleted, "g1"
			if got := GrantRecord(AuditTypeRBACGrantDeleted, tc.grant); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("record\n got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}
