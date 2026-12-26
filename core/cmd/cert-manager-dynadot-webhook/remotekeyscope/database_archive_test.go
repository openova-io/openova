package remotekeyscope

// The admission rule database-archive-name of bp-cnpg: a running database
// keeps the name of its archive. Evaluated like the remote-key rule, on a
// render of platform/cnpg/chart. The rule judges updates only, so the cases
// give the Cluster before and after.

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
)

const (
	archivePolicy   = "database-archive-name"
	archiveTemplate = "templates/archive-name-policy.yaml"
	// cnpgChart is bp-cnpg, from the folder of this package.
	cnpgChart = "../../../../platform/cnpg/chart"
)

var (
	cnpgDepsOnce sync.Once
	cnpgDepsOut  []byte
	cnpgDepsErr  error
)

// renderCNPG renders the whole of bp-cnpg with the given extra arguments.
func renderCNPG(t *testing.T, args ...string) []byte {
	t.Helper()
	cnpgDepsOnce.Do(func() {
		cnpgDepsOut, cnpgDepsErr = exec.Command("sh", helmDep, "build", cnpgChart).CombinedOutput()
	})
	if cnpgDepsErr != nil {
		t.Fatalf("sh %s build %s: %v\n%s", helmDep, cnpgChart, cnpgDepsErr, cnpgDepsOut)
	}
	cmd := exec.Command("helm", append([]string{"template", "cnpg", cnpgChart, "--namespace", "cnpg-system"}, args...)...) // #nosec G204 -- fixed helm arguments of this test
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd.String(), err, stderr.String())
	}
	return out
}

func renderArchiveRule(t *testing.T) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	return decodeNamed(t, renderCNPG(t, "--show-only", archiveTemplate), archivePolicy)
}

// cluster is the database "db". archive is its serverName; "-" leaves the
// backup part out and "" leaves only the serverName out. archiving is the
// status of the condition ContinuousArchiving; "" leaves the status out.
func cluster(archive, archiving string) *unstructured.Unstructured {
	spec := map[string]any{"instances": int64(1)}
	if archive != "-" {
		store := map[string]any{"destinationPath": "s3://bucket/database/r1/team"}
		if archive != "" {
			store["serverName"] = archive
		}
		spec["backup"] = map[string]any{"barmanObjectStore": store}
	}
	obj := map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]any{"name": "db", "namespace": "team"},
		"spec":     spec,
	}
	if archiving != "" {
		obj["status"] = map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": "True"},
			map[string]any{"type": "ContinuousArchiving", "status": archiving},
		}}
	}
	return &unstructured.Unstructured{Object: obj}
}

// decideUpdate evaluates the compiled policy on the update of before to after.
func decideUpdate(t *testing.T, c compiled, before, after *unstructured.Unstructured) validating.PolicyDecision {
	t.Helper()
	gvk := after.GroupVersionKind()
	gvr := schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: "clusters"}
	ns := after.GetNamespace()
	attr := admission.NewAttributesRecord(after, before, gvk, ns, after.GetName(), gvr, "", admission.Update,
		&metav1.UpdateOptions{}, false, &user.DefaultInfo{Name: "system:serviceaccount:flux-system:helm-controller"})
	versioned := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvk, VersionedObject: after, VersionedOldObject: before}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	res := c.validator.Validate(context.Background(), gvr, versioned, nil, namespace, celconfig.RuntimeCELCostBudget, nil)
	if len(res.Decisions) != 1 || c.n != 1 {
		t.Fatalf("%d decisions for %d validations, want one: %+v", len(res.Decisions), c.n, res.Decisions)
	}
	return res.Decisions[0]
}

const (
	life1 = "db-20260101t000000z"
	life2 = "db-20260202t000000z"
)

func TestDatabaseArchiveName(t *testing.T) {
	pol, bind := renderArchiveRule(t)
	if pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", pol.Spec.FailurePolicy)
	}
	if len(bind.Spec.ValidationActions) != 1 || bind.Spec.ValidationActions[0] != admissionregistrationv1.Deny {
		t.Errorf("validationActions %v, want Deny", bind.Spec.ValidationActions)
	}
	rules := pol.Spec.MatchConstraints.ResourceRules
	if len(rules) != 1 || len(rules[0].Operations) != 1 || rules[0].Operations[0] != admissionregistrationv1.Update {
		t.Errorf("the rule judges %+v, want updates only: a new database always takes a new name", rules)
	}
	cases := []struct {
		name          string
		before, after *unstructured.Unstructured
		admit         bool
	}{
		{"the name stays", cluster(life1, "True"), cluster(life1, "True"), true},
		{"the name stays while archiving fails", cluster(life1, "False"), cluster(life1, "False"), true},
		{"a first archive", cluster("-", ""), cluster(life1, ""), true},
		{"no archive before and after", cluster("-", ""), cluster("-", ""), true},
		{"the archive is given up", cluster(life1, "True"), cluster("-", "True"), true},
		{"the default name written out", cluster("", "True"), cluster("db", "True"), true},
		{"a running database takes a later name", cluster(life1, "True"), cluster(life2, "True"), false},
		{"a running database goes back to the plain name", cluster(life1, "True"), cluster("db", "True"), false},
		{"a running database loses its serverName", cluster(life1, "True"), cluster("", "True"), false},
		{"a running database with the plain name takes a new one", cluster("db", "True"), cluster(life1, "True"), false},
		{"the cure by hand: a later name while archiving fails", cluster(life1, "False"), cluster(life2, "False"), true},
		{"the cure by hand from the plain name", cluster("db", "False"), cluster(life1, "False"), true},
		{"the cure by hand before any status", cluster("db", ""), cluster(life1, ""), true},
		{"a rollback to an earlier life while archiving fails", cluster(life2, "False"), cluster(life1, "False"), false},
		{"a rollback to the plain name while archiving fails", cluster(life1, "False"), cluster("db", "False"), false},
	}
	for _, strict := range []bool{true, false} {
		c := compile(pol, strict)
		if len(c.errs) > 0 {
			t.Fatalf("strict cost %v: the rule does not compile: %v", strict, c.errs)
		}
		for _, tc := range cases {
			d := decideUpdate(t, c, tc.before, tc.after)
			if d.Evaluation == validating.EvalError {
				t.Errorf("%s: evaluation error: %s", tc.name, d.Message)
				continue
			}
			if got := d.Action == validating.ActionAdmit; got != tc.admit {
				t.Errorf("%s: admitted %v, want %v (%s)", tc.name, got, tc.admit, d.Message)
			}
		}
	}
}

// TestDatabaseArchiveNameHarnessCanFail: an open rule admits what the rule
// refuses, so a refusal above comes from the rule and not from the harness.
func TestDatabaseArchiveNameHarnessCanFail(t *testing.T) {
	pol, _ := renderArchiveRule(t)
	open := pol.DeepCopy()
	open.Spec.Validations[0].Expression = "true"
	c := compile(open, true)
	if len(c.errs) > 0 {
		t.Fatalf("the open rule does not compile: %v", c.errs)
	}
	if d := decideUpdate(t, c, cluster(life1, "True"), cluster("db", "True")); d.Action != validating.ActionAdmit {
		t.Fatalf("a rule that admits everything refused: %+v", d)
	}
}

// TestDatabaseArchiveNameOnlyWithThePlatform: the operator of an Organization
// is installed without webhooks and owns nothing cluster-wide.
func TestDatabaseArchiveNameOnlyWithThePlatform(t *testing.T) {
	if !strings.Contains(string(renderCNPG(t)), "name: "+archivePolicy) {
		t.Fatal("the platform's release does not carry the rule")
	}
	out := string(renderCNPG(t,
		"--set", "cloudnative-pg.webhook.mutating.create=false",
		"--set", "cloudnative-pg.webhook.validating.create=false",
		"--set", "cloudnative-pg.rbac.create=false",
		"--set", "cloudnative-pg.config.clusterWide=false"))
	if strings.Contains(out, "ValidatingAdmissionPolicy") {
		t.Fatal("the release of an Organization carries a cluster-wide admission rule")
	}
}
