package v1alpha1_test

import (
	"strings"
	"testing"
)

// patchPolicyCRD is the PatchPolicy definition as bp-machine-operations
// installs it. Its CEL rules are checked here because this module already
// carries the API server's schema checks (crd_test.go).
const patchPolicyCRD = "../../../../../platform/machine-operations/chart/crds/patchpolicies.yaml"

// patchPolicy is a PatchPolicy with the given machine selector.
func patchPolicy(selector map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "machines.openova.io/v1alpha1", "kind": "PatchPolicy",
		"metadata": map[string]any{"name": "monthly", "namespace": "catalyst-infra"},
		"spec": map[string]any{
			"machineSelector": selector,
			"windowRef":       map[string]any{"name": "nightly"},
			"rings":           []any{map[string]any{"name": "r1", "matchLabels": map[string]any{"ring": "one"}}},
		},
	}
}

// TestPatchPolicyRefusesAnEmptyMachineSelector: a policy that patches and
// reboots machines states what it selects; an empty selector is refused by the
// definition's rule, and a selector with one entry is accepted.
func TestPatchPolicyRefusesAnEmptyMachineSelector(t *testing.T) {
	k := readSchema(t, patchPolicyCRD)
	accepted := map[string]map[string]any{
		"one label":         {"matchLabels": map[string]any{"env": "prod"}},
		"every machine":     {"matchExpressions": []any{map[string]any{"key": "machines.openova.io/class", "operator": "Exists"}}},
		"label and express": {"matchLabels": map[string]any{"env": "prod"}, "matchExpressions": []any{map[string]any{"key": "zone", "operator": "Exists"}}},
	}
	for name, sel := range accepted {
		if errs := k.check(patchPolicy(sel)); len(errs) != 0 {
			t.Errorf("%s: refused: %v", name, errs)
		}
	}
	refused := map[string]map[string]any{
		"no field":          {},
		"empty labels":      {"matchLabels": map[string]any{}},
		"empty expressions": {"matchExpressions": []any{}},
		"both empty":        {"matchLabels": map[string]any{}, "matchExpressions": []any{}},
	}
	for name, sel := range refused {
		errs := k.check(patchPolicy(sel))
		if len(errs) == 0 || !strings.Contains(errs.ToAggregate().Error(), "empty machineSelector is refused") {
			t.Errorf("%s: want the empty-selector refusal, got %v", name, errs)
		}
	}
}
