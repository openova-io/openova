package remotekeyscope

// The namespaces of an Organization (SEC-632). An Organization's namespace can
// receive an ExternalSecret from what the Organization installs, so the rule
// judges it like every other namespace: a key of another namespace is refused,
// and the cluster-wide store vault-region1 serves no such namespace at all. The
// store of an Organization's namespace is the SecretStore openbao, whose OpenBao
// role is bound to the prefix openova/apps/<namespace>/.

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
)

// own makes obj name the SecretStore openbao of its namespace.
func own(obj *unstructured.Unstructured) *unstructured.Unstructured {
	if obj.GetKind() == "PushSecret" {
		return set(obj, []any{ref("SecretStore", "openbao")}, "secretStoreRefs")
	}
	return set(obj, ref("SecretStore", "openbao"), "secretStoreRef")
}

// TestOrganizationNamespaceIsJudged: the binding leaves out no namespace, so
// the decisions below hold in the namespace of an Organization too.
func TestOrganizationNamespaceIsJudged(t *testing.T) {
	pol, bind := renderDefault(t)
	if bind.Spec.MatchResources != nil {
		t.Fatalf("the binding leaves out some namespaces: %+v", bind.Spec.MatchResources)
	}
	if m := pol.Spec.MatchConstraints; m.NamespaceSelector != nil || m.ObjectSelector != nil || len(m.ExcludeResourceRules) > 0 {
		t.Fatalf("the policy leaves out some objects: %+v", m)
	}
	find := func(path string) map[string]any {
		return map[string]any{"find": map[string]any{"path": path, "name": map[string]any{"regexp": ".*"}}}
	}
	for _, strict := range []bool{false, true} {
		c := compile(pol, strict)
		check(t, c, []evalCase{
			{"a value of the own prefix through the own store", own(externalSecret("acme", []string{"openova/apps/acme/sso/acme/reader"})), true},
			{"a value of another Organization", own(externalSecret("acme", []string{"openova/apps/other/db"})), false},
			{"a value of a namespace whose name begins alike", own(externalSecret("acme", []string{"openova/apps/acme-two/db"})), false},
			{"a sign-in value of another Organization", externalSecret("acme", []string{"sso/other/reader"}), false},
			{"a value of the platform", externalSecret("acme", []string{"catalyst/x"}), false},
			{"one own and one foreign value", own(externalSecret("acme", []string{"openova/apps/acme/db", "openova/apps/other/db"})), false},
			{"an extract of another Organization", own(externalSecret("acme", nil, map[string]any{"extract": map[string]any{"key": "openova/apps/other/db"}})), false},
			{"a find over every Organization", own(externalSecret("acme", nil, find("openova/apps/"))), false},
			{"a push of an own value through the own store", own(pushSecret("acme", "openova/apps/acme/db")), true},
			{"a push over a value of another Organization", own(pushSecret("acme", "openova/apps/other/db")), false},
		}, pol.Spec.Validations[0].Message)
		check(t, c, []evalCase{
			{"an own value through the cluster-wide store", externalSecret("acme", []string{"openova/apps/acme/db"}), false},
			{"a push of an own value through the cluster-wide store", pushSecret("acme", "openova/apps/acme/db"), false},
		}, pol.Spec.Validations[1].Message)
	}
}

// peer makes obj name the store of the peer region. That store serves every
// namespace and signs in with one identity for all of them, so only the rule
// keeps an Organization out of another's values there.
func peer(obj *unstructured.Unstructured) *unstructured.Unstructured {
	if obj.GetKind() == "PushSecret" {
		return set(obj, []any{ref("ClusterSecretStore", "vault-region2")}, "secretStoreRefs")
	}
	return set(obj, ref("ClusterSecretStore", "vault-region2"), "secretStoreRef")
}

// pushAll is a PushSecret in ns without data that writes through dataTo into
// store; an empty key leaves remoteKey out.
func pushAll(ns, store, key string) *unstructured.Unstructured {
	entry := map[string]any{"storeRef": ref("ClusterSecretStore", store)}
	if key != "" {
		entry["remoteKey"] = key
	}
	obj := peer(pushSecret(ns))
	unstructured.RemoveNestedField(obj.Object, "spec", "data")
	return set(obj, []any{entry}, "dataTo")
}

// TestPeerStoreReachesOnlyTheOwnValues: through the store of the peer region an
// Organization reaches its own values and no shape of a reference reaches
// another's. Each group is one way around a rule that reads only data and
// dataFrom and compares only the beginning of the key.
func TestPeerStoreReachesOnlyTheOwnValues(t *testing.T) {
	pol, _ := renderDefault(t)
	extract := func(key string) map[string]any {
		return map[string]any{"extract": map[string]any{"key": key}}
	}
	find := func(path string) map[string]any {
		return map[string]any{"find": map[string]any{"path": path, "name": map[string]any{"regexp": ".*"}}}
	}
	for _, strict := range []bool{false, true} {
		c := compile(pol, strict)
		t.Run("own values", func(t *testing.T) {
			check(t, c, []evalCase{
				{"a read", peer(externalSecret("acme", []string{"openova/apps/acme/db"})), true},
				{"a read with dots inside a segment", peer(externalSecret("acme", []string{"openova/apps/acme/db.regions/x", "openova/apps/acme/..x"})), true},
				{"a push", peer(pushSecret("acme", "openova/apps/acme/db")), true},
				{"a push of a whole Secret", pushAll("acme", "vault-region2", "openova/apps/acme/db"), true},
			}, pol.Spec.Validations[0].Message)
		})
		t.Run("dataTo", func(t *testing.T) {
			check(t, c, []evalCase{
				{"a push of a whole Secret over a value of another Organization", pushAll("acme", "vault-region2", "openova/apps/globex/db"), false},
				{"a push of a whole Secret without a key", pushAll("acme", "vault-region2", ""), false},
			}, pol.Spec.Validations[0].Message)
			check(t, c, []evalCase{
				{"a push of a whole Secret through the cluster-wide store", pushAll("acme", "vault-region1", "openova/apps/acme/db"), false},
			}, pol.Spec.Validations[1].Message)
		})
		t.Run("dot segments", func(t *testing.T) {
			check(t, c, []evalCase{
				{"a read", peer(externalSecret("acme", []string{"openova/apps/acme/../globex/db"})), false},
				{"a read under the namespace's other prefix", peer(externalSecret("acme", []string{"acme/../openova/apps/globex/db"})), false},
				{"a read that ends in the parent", peer(externalSecret("acme", []string{"openova/apps/acme/.."})), false},
				{"a read with a single dot", peer(externalSecret("acme", []string{"openova/apps/acme/./db"})), false},
				{"an extract", peer(externalSecret("acme", nil, extract("openova/apps/acme/../globex/db"))), false},
				{"a find", peer(externalSecret("acme", nil, find("openova/apps/acme/../"))), false},
				{"a push", peer(pushSecret("acme", "openova/apps/acme/../globex/db")), false},
				{"a push of a whole Secret", pushAll("acme", "vault-region2", "openova/apps/acme/../globex/db"), false},
			}, pol.Spec.Validations[0].Message)
		})
		t.Run("a namespace named like the store's first segment", func(t *testing.T) {
			check(t, c, []evalCase{
				{"its own value", peer(externalSecret("openova", []string{"openova/apps/openova/db"})), true},
				{"a read of another Organization", peer(externalSecret("openova", []string{"openova/apps/globex/db"})), false},
				{"a push over another Organization", peer(pushSecret("openova", "openova/apps/globex/db")), false},
			}, pol.Spec.Validations[0].Message)
		})
		t.Run("a namespace named like the mount", func(t *testing.T) {
			check(t, c, []evalCase{
				{"its own value", peer(externalSecret("secret", []string{"openova/apps/secret/db"})), true},
				{"a read of another Organization", peer(externalSecret("secret", []string{"secret/openova/apps/globex/db"})), false},
				{"a push over another Organization", peer(pushSecret("secret", "secret/data/openova/apps/globex/db")), false},
			}, pol.Spec.Validations[0].Message)
		})
	}
}

// TestUnchangedSpecIsNotJudgedAgain: the operator writes finalizers and labels
// on an object that was admitted before the rule reached its namespace. Such an
// update passes; an update that changes the spec is judged like a create.
func TestUnchangedSpecIsNotJudgedAgain(t *testing.T) {
	pol, _ := renderDefault(t)
	c := compile(pol, true)
	if len(c.errs) > 0 {
		t.Fatalf("the rendered policy does not compile: %v", c.errs)
	}
	old := externalSecret("acme", []string{"sso/acme/reader"})
	labelled := old.DeepCopy()
	labelled.SetLabels(map[string]string{"a": "b"})
	for _, tc := range []struct {
		name   string
		obj    *unstructured.Unstructured
		judged bool
		admit  bool
	}{
		{"a label on an object from before the rule", labelled, false, true},
		{"the same object with a value of another Organization", externalSecret("acme", []string{"sso/other/reader"}), true, false},
		{"the same object moved to the own store and prefix", own(externalSecret("acme", []string{"openova/apps/acme/sso/acme/reader"})), true, true},
	} {
		attr := admission.NewAttributesRecord(tc.obj, old, gvkExternalSecret, "acme", "probe", gvrExternalSecret, "", admission.Update,
			&metav1.UpdateOptions{}, false, &user.DefaultInfo{Name: "system:serviceaccount:external-secrets-system:external-secrets"})
		versioned := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvkExternalSecret, VersionedObject: tc.obj, VersionedOldObject: old}
		res := c.validator.Validate(context.Background(), gvrExternalSecret, versioned, nil,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}, celconfig.RuntimeCELCostBudget, nil)
		if judged := len(res.Decisions) > 0; judged != tc.judged {
			t.Errorf("%s: judged %v, want %v: %+v", tc.name, judged, tc.judged, res.Decisions)
		}
		admit := true
		for _, d := range res.Decisions {
			if d.Evaluation == validating.EvalError {
				t.Errorf("%s: the evaluation failed: %s", tc.name, d.Message)
			}
			admit = admit && d.Action == validating.ActionAdmit
		}
		if admit != tc.admit {
			t.Errorf("%s: admitted %v, want %v: %+v", tc.name, admit, tc.admit, res.Decisions)
		}
	}
}
