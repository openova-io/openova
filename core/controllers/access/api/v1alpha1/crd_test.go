package v1alpha1_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	apivalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// targetCRD is the AccessTarget definition as the chart installs it.
const targetCRD = "../../../../../platform/guacamole/chart/crds/accesstarget.yaml"

// targetSchema holds the three checks the API server runs on a write of an
// AccessTarget: the OpenAPI schema (enums, patterns, bounds), the list types
// (a set holds no item twice) and the CEL rules.
type targetSchema struct {
	structural *structuralschema.Structural
	openapi    apivalidation.SchemaValidator
	rules      *cel.Validator
}

func readTargetSchema(t *testing.T) targetSchema {
	t.Helper()
	raw, err := os.ReadFile(targetCRD)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	for _, v := range crd.Spec.Versions {
		if v.Name != "v1alpha1" || v.Schema == nil {
			continue
		}
		internal := &apiextensions.JSONSchemaProps{}
		if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v.Schema.OpenAPIV3Schema, internal, nil); err != nil {
			t.Fatal(err)
		}
		structural, err := structuralschema.NewStructural(internal)
		if err != nil {
			t.Fatal(err)
		}
		openapi, _, err := apivalidation.NewSchemaValidator(internal)
		if err != nil {
			t.Fatal(err)
		}
		rules := cel.NewValidator(structural, true, celconfig.PerCallLimit)
		if rules == nil {
			t.Fatal("the definition carries no CEL rule")
		}
		return targetSchema{structural: structural, openapi: openapi, rules: rules}
	}
	t.Fatalf("%s has no v1alpha1 schema", targetCRD)
	return targetSchema{}
}

// check returns what the API server refuses in the create of obj.
func (k targetSchema) check(obj map[string]any) field.ErrorList {
	errs := apivalidation.ValidateCustomResource(nil, obj, k.openapi)
	errs = append(errs, listtype.ValidateListSetsAndMaps(nil, k.structural, obj)...)
	celErrs, _ := k.rules.Validate(context.Background(), nil, k.structural, obj, nil, celconfig.RuntimeCELCostBudget)
	return append(errs, celErrs...)
}

// machine is a valid ssh block; mut changes it before the target is built.
func machine(mut func(m map[string]any)) map[string]any {
	m := map[string]any{"host": "db-1.acme.internal", "port": int64(2222), "principals": []any{"ops", "deploy"},
		"hostKey": "db-1.acme.internal ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"}
	if mut != nil {
		mut(m)
	}
	return m
}

func target(spec map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "access.openova.io/v1alpha1",
		"kind":       "AccessTarget",
		"metadata":   map[string]any{"name": "db-1", "namespace": "acme"},
		"spec":       spec,
	}
}

func principals(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = "u" + strings.Repeat("a", i+1)
	}
	return out
}

// TestTargetSSHRules proves each rule of the ssh block can fail: a create that
// breaks it is refused with the rule's own words, and the targets that keep
// every rule, of either kind, are accepted, so no rule is dead.
func TestTargetSSHRules(t *testing.T) {
	k := readTargetSchema(t)
	accepted := map[string]map[string]any{
		"a machine by name":                {"kind": "ssh", "ssh": machine(nil)},
		"a machine by IPv4, port absent":   {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["host"] = "10.0.4.7"; delete(m, "port"); delete(m, "hostKey") })},
		"sixteen principals":               {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = principals(16) })},
		"a principal of 32 characters":     {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"_" + strings.Repeat("a", 31)} })},
		"a host key of 8192 characters":    {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["hostKey"] = strings.Repeat("a", 8192) })},
		"a pod target, no machine":         {"kind": "pod", "pod": map[string]any{"selector": map[string]any{"app": "api"}}},
		"port 65535 and a hyphenated name": {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["port"] = int64(65535); m["principals"] = []any{"git-deploy"} })},
		"port 1 and a host of one label":   {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["port"] = int64(1); m["host"] = "db" })},
	}
	for name, spec := range accepted {
		if errs := k.check(target(spec)); len(errs) != 0 {
			t.Errorf("%s: refused: %v", name, errs)
		}
	}
	both := "spec.ssh is required when spec.kind is ssh, and forbidden otherwise"
	refused := map[string]struct {
		spec map[string]any
		want string
	}{
		"kind ssh without its machine":   {map[string]any{"kind": "ssh"}, both},
		"kind pod with a machine":        {map[string]any{"kind": "pod", "pod": map[string]any{"selector": map[string]any{"app": "api"}}, "ssh": machine(nil)}, both},
		"an unknown kind":                {map[string]any{"kind": "rdp"}, "spec.kind"},
		"no host":                        {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { delete(m, "host") })}, "spec.ssh.host"},
		"a host in upper case":           {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["host"] = "DB-1.acme.internal" })}, "spec.ssh.host"},
		"a host with a port":             {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["host"] = "db-1:22" })}, "spec.ssh.host"},
		"a host of 254 characters":       {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["host"] = strings.Repeat("a.", 126) + "ab" })}, "spec.ssh.host"},
		"port 0":                         {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["port"] = int64(0) })}, "spec.ssh.port"},
		"port 65536":                     {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["port"] = int64(65536) })}, "spec.ssh.port"},
		"no principals field":            {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { delete(m, "principals") })}, "spec.ssh.principals"},
		"no principal":                   {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{} })}, "should have at least 1 items"},
		"seventeen principals":           {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = principals(17) })}, "must have at most 16 items"},
		"a principal in upper case":      {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"Ops"} })}, "spec.ssh.principals[0]"},
		"a principal opening on a digit": {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"ops", "1ops"} })}, "spec.ssh.principals[1]"},
		"a principal of 33 characters":   {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"_" + strings.Repeat("a", 32)} })}, "spec.ssh.principals[0]"},
		"the same principal twice":       {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"ops", "ops"} })}, "Duplicate value"},
		"a host key of two lines":        {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["hostKey"] = "db-1 ssh-ed25519 AAAA\nevil ssh-ed25519 BBBB" })}, "spec.ssh.hostKey"},
		"a host key with a return":       {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["hostKey"] = "db-1 ssh-ed25519 AAAA\r" })}, "spec.ssh.hostKey"},
		"a host key of 8193 characters":  {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["hostKey"] = strings.Repeat("a", 8193) })}, "spec.ssh.hostKey"},
	}
	for name, c := range refused {
		errs := k.check(target(c.spec))
		if len(errs) == 0 {
			t.Errorf("%s: accepted", name)
			continue
		}
		if got := errs.ToAggregate().Error(); !strings.Contains(got, c.want) {
			t.Errorf("%s: refused for another reason, want %q in: %s", name, c.want, got)
		}
	}
}
