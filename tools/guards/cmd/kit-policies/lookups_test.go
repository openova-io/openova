package main

import (
	"strings"
	"testing"
)

// A policy that looks up a custom kind is judged with the objects of that kind
// beside the policies that mutate; the copy of a judged object that a second
// release renders finds them too; a lookup of a kind the render does not define
// is a refusal.
func TestJudgeLooksUpCustomKinds(t *testing.T) {
	needTools(t)
	const api = "things.example/v1"
	definition := func(kind, plural string) obj {
		return obj{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "metadata": obj{"name": plural + ".things.example"},
			"spec": obj{"group": "things.example", "scope": "Namespaced", "names": obj{"kind": kind, "plural": plural, "singular": strings.ToLower(kind), "listKind": kind + "List"},
				"versions": []any{obj{"name": "v1", "served": true, "storage": true, "schema": obj{"openAPIV3Schema": obj{"type": "object", "x-kubernetes-preserve-unknown-fields": true}}}}}}
	}
	object := func(kind, name, owner string) obj {
		return obj{"apiVersion": api, "kind": kind, "metadata": obj{"name": name, "namespace": "apps"}, "spec": obj{"owner": owner}}
	}
	engine := obj{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": obj{"name": "engine", "namespace": "kyverno",
		"labels": obj{"app.kubernetes.io/part-of": "kyverno", "app.kubernetes.io/component": "admission-controller"}},
		"spec": obj{"selector": obj{"matchLabels": obj{"a": "b"}}, "template": obj{"metadata": obj{"labels": obj{"a": "b"}}, "spec": obj{"containers": []any{obj{"name": "c", "image": "x"}}}}}}
	stamps := obj{"apiVersion": "policies.kyverno.io/v1", "kind": "MutatingPolicy", "metadata": obj{"name": "stamps"},
		"spec": obj{"matchConstraints": obj{"resourceRules": []any{obj{"apiGroups": []any{"apps"}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE"}, "resources": []any{"deployments"}}}},
			"mutations": []any{obj{"patchType": "ApplyConfiguration", "applyConfiguration": obj{"expression": `Object{metadata: Object.metadata{labels: Object.metadata.labels{stamp: "true"}}}`}}}}}
	known := obj{"apiVersion": "policies.kyverno.io/v1", "kind": "ValidatingPolicy", "metadata": obj{"name": "known-owner"},
		"spec": obj{"validationActions": []any{"Deny"},
			"matchConstraints": obj{"resourceRules": []any{obj{"apiGroups": []any{"things.example"}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE"}, "resources": []any{"things"}}}},
			"variables":        []any{obj{"name": "owners", "expression": `dyn(resource.List("things.example/v1", "owners", "apps").items).map(o, o.metadata.name)`}},
			"validations":      []any{obj{"expression": "object.spec.owner in variables.owners", "message": "the owner is not known"}}}}
	render := []obj{engine, stamps, known, definition("Thing", "things"), object("Thing", "good", "ann"), object("Thing", "bad", "bob"), object("Thing", "good", "ann")}
	refused := func(objects []obj) string {
		e := &env{work: t.TempDir(), kyverno: "kyverno"}
		v, err := e.judge(objects)
		if err != nil {
			t.Fatal(err)
		}
		if v.mutating != 1 || v.enforcing != 1 {
			t.Errorf("%d mutating and %d enforcing policies; want one of each", v.mutating, v.enforcing)
		}
		names := []string{}
		for _, r := range v.refusals {
			names = append(names, r.Name+" by "+r.Policy)
		}
		return strings.Join(names, ", ")
	}
	if got := refused(append(render, definition("Owner", "owners"), object("Owner", "ann", ""))); got != "bad by known-owner" {
		t.Errorf("refused %q; want the object of the unknown owner alone", got)
	}
	if got := refused(render); !strings.Contains(got, "good by known-owner") {
		t.Errorf("refused %q; want every object, because the render does not define the kind that is looked up", got)
	}
}
