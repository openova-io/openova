package remotekeyscope

// The admission rules copier-own-copies and copier-mark of bp-reflector
// (SOV-737): the copier of Secrets writes only its own copies, and only the
// copier puts its mark on an object that exists. Evaluated like the other rules
// of this package, on a render of platform/reflector/chart.

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
)

const (
	reflectorChart = repoRoot + "/platform/reflector/chart"
	copier         = saPrefix + "reflector:reflector"
	copierPrefix   = "reflector.v1.k8s.emberstack.com/"
	copiedValue    = "bWFya2VyLXZhbHVl"
)

var reflectorRender chartRender

func copierPolicy(t *testing.T, name string) *admissionregistrationv1.ValidatingAdmissionPolicy {
	t.Helper()
	out, err := reflectorRender.template(t, reflectorChart, "--namespace", "reflector", "--name-template", "reflector",
		"--show-only", "templates/copier-own-copies.yaml")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	pol, bind := decodeNamed(t, out, name)
	if pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("%s: failurePolicy %v, want Fail", name, pol.Spec.FailurePolicy)
	}
	if len(bind.Spec.ValidationActions) != 1 || bind.Spec.ValidationActions[0] != admissionregistrationv1.Deny {
		t.Errorf("%s: validationActions %v, want Deny", name, bind.Spec.ValidationActions)
	}
	return pol
}

// copyOf is team/login with a value, as a copy of source with the mark; ""
// leaves an annotation out.
func copyOf(kind, source, mark string) *unstructured.Unstructured {
	o := scopedObject(kind, "team", "login", map[string]any{"data": map[string]any{"v": copiedValue}})
	a := map[string]string{"note": copiedValue}
	if source != "" {
		a[copierPrefix+"reflects"] = source
	}
	if mark != "" {
		a[copierPrefix+"auto-reflects"] = mark
	}
	o.SetAnnotations(a)
	return o
}

func holding(o *unstructured.Unstructured, field string, data map[string]any) *unstructured.Unstructured {
	out := o.DeepCopy()
	delete(out.Object, "data")
	if field != "" {
		out.Object[field] = data
	}
	return out
}

type copierWrite struct {
	name     string
	user     string
	now, new *unstructured.Unstructured // no now: a creation; no new: a deletion
	admit    bool
}

// judge says whether the rule refuses the write, and with which message.
func judge(t *testing.T, c compiled, w copierWrite) (refused bool, message string) {
	t.Helper()
	o, op, opts := w.new, admission.Update, runtime.Object(&metav1.UpdateOptions{})
	switch {
	case w.now == nil:
		op, opts = admission.Create, &metav1.CreateOptions{}
	case w.new == nil:
		o, op, opts = w.now, admission.Delete, &metav1.DeleteOptions{}
	}
	var object, old runtime.Object
	if w.new != nil {
		object = w.new
	}
	if w.now != nil {
		old = w.now
	}
	gvr, _ := scopedResource(o.GetKind())
	gvk := o.GroupVersionKind()
	attr := admission.NewAttributesRecord(object, old, gvk, o.GetNamespace(), o.GetName(), gvr, "", op, opts, false, &user.DefaultInfo{Name: w.user})
	versioned := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvk, VersionedObject: object, VersionedOldObject: old}
	res := c.validator.Validate(context.Background(), gvr, versioned, nil,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: o.GetNamespace()}}, celconfig.RuntimeCELCostBudget, nil)
	for _, d := range res.Decisions {
		if d.Evaluation == validating.EvalError {
			t.Fatalf("%s: evaluation error: %s", w.name, d.Message)
		}
		if d.Action == validating.ActionDeny {
			refused, message = true, d.Message
		}
	}
	return refused, message
}

func wrongCopies(t *testing.T, c compiled, table []copierWrite) []string {
	t.Helper()
	var out []string
	for _, w := range table {
		refused, message := judge(t, c, w)
		switch {
		case refused == w.admit:
			out = append(out, fmt.Sprintf("%s: refused %t (%s), want admit=%t", w.name, refused, message, w.admit))
		case refused && !strings.Contains(message, "team/login"):
			out = append(out, w.name+": the refusal does not name the object: "+message)
		case strings.Contains(message, copiedValue):
			out = append(out, w.name+": the refusal holds a value")
		}
	}
	return out
}

func ownCopiesTable(kind string) []copierWrite {
	const source, other, itself = "sources/login", "elsewhere/login", "team/login"
	auto, declared := copyOf(kind, source, "True"), copyOf(kind, "sources/another-name", "False")
	foreign, claimed := copyOf(kind, "", ""), copyOf(kind, source, "")
	filled := func(o *unstructured.Unstructured) *unstructured.Unstructured {
		out := o.DeepCopy()
		a := out.GetAnnotations()
		a[copierPrefix+"auto-reflects"] = "False"
		out.SetAnnotations(a)
		return out
	}
	empty := map[string]any{"v": "", "w": ""}
	return []copierWrite{
		{"creates a copy of a list", copier, nil, auto, true},
		{"creates a declared copy", copier, nil, declared, true},
		{"creates a copy of a list under another name", copier, nil, copyOf(kind, "sources/another-name", "True"), false},
		{"creates an object without a source", copier, nil, foreign, false},
		{"creates an object without the mark", copier, nil, claimed, false},
		{"creates a copy of itself", copier, nil, copyOf(kind, itself, "True"), false},

		{"changes its copy", copier, auto, labelled(auto), true},
		{"changes a declared copy it filled", copier, declared, labelled(declared), true},
		{"turns a declared copy into one of a list", copier, copyOf(kind, source, "False"), auto, true},
		{"fills a declared copy without data", copier, holding(claimed, "", nil), filled(claimed), true},
		{"fills a declared copy whose values are empty", copier, holding(claimed, "data", empty), filled(claimed), true},
		{"writes over another program's object", copier, foreign, auto, false},
		{"writes over an empty object of another program", copier, holding(foreign, "", nil), auto, false},
		{"writes over content on the word of the source annotation alone", copier, claimed, auto, false},
		{"writes over binary content on that word", copier, holding(claimed, "binaryData", map[string]any{"v": copiedValue}), auto, false},
		{"writes another source over its copy", copier, auto, copyOf(kind, other, "True"), false},
		{"writes over a mark without a source", copier, copyOf(kind, "", "True"), auto, false},
		{"writes over an original that its own list names", copier, copyOf(kind, itself, "True"), copyOf(kind, itself, "True"), false},

		{"deletes its copy of a list", copier, auto, nil, true},
		{"deletes a declared copy it filled", copier, copyOf(kind, source, "False"), nil, true},
		{"deletes another program's object", copier, foreign, nil, false},
		{"deletes a claimed copy of its source's name", copier, claimed, nil, true},
		{"deletes a declared copy under another name it filled", copier, declared, nil, true},
		{"deletes a claimed copy whose source has another name", copier, copyOf(kind, "sources/another-name", ""), nil, false},
		{"deletes an object that claims to be a copy of itself", copier, copyOf(kind, itself, ""), nil, false},
		{"deletes on the word of the mark alone", copier, copyOf(kind, "", "True"), nil, false},
		{"deletes a declared copy it never filled", copier, holding(claimed, "", nil), nil, true},
		{"deletes an original that its own list names", copier, copyOf(kind, itself, "True"), nil, false},

		{"another account is not judged", helmController, foreign, nil, true},
		{"another account's update is not judged", helmController, foreign, labelled(foreign), true},
	}
}

func TestCopierWritesOnlyItsOwnCopies(t *testing.T) {
	pol := copierPolicy(t, "copier-own-copies")
	c := compile(pol, true)
	if len(c.errs) > 0 {
		t.Fatalf("the rule does not compile: %v", c.errs)
	}
	for _, kind := range []string{"Secret", "ConfigMap"} {
		for _, m := range wrongCopies(t, c, ownCopiesTable(kind)) {
			t.Errorf("%s: the copier %s", kind, m)
		}
	}
	rule := pol.Spec.MatchConstraints.ResourceRules[0]
	if got := fmt.Sprint(rule.Operations, rule.Resources); got != "[CREATE UPDATE DELETE] [secrets configmaps]" {
		t.Errorf("the rule judges %s", got)
	}
}

func markTable() []copierWrite {
	foreign, own := copyOf("Secret", "", ""), copyOf("Secret", "sources/login", "True")
	return []copierWrite{
		{"the copier marks what it fills", copier, copyOf("Secret", "sources/login", ""), own, true},
		{"another account marks an existing object", helmController, foreign, own, false},
		{"another account changes the mark", helmController, own, copyOf("Secret", "sources/login", "False"), false},
		{"another account names a source", helmController, foreign, copyOf("Secret", "sources/login", ""), true},
		{"another account writes a copy and keeps the mark", helmController, own, labelled(own), true},
		{"another account takes the mark away", helmController, own, copyOf("Secret", "sources/login", ""), true},
		{"another account changes an object without annotations", helmController, secretOf("team", "Opaque"), labelled(secretOf("team", "Opaque")), true},
	}
}

func TestOnlyTheCopierMarksAnExistingObject(t *testing.T) {
	pol := copierPolicy(t, "copier-mark")
	c := compile(pol, true)
	if len(c.errs) > 0 {
		t.Fatalf("the rule does not compile: %v", c.errs)
	}
	for _, m := range wrongCopies(t, c, markTable()) {
		t.Error(m)
	}
	if got := fmt.Sprint(pol.Spec.MatchConstraints.ResourceRules[0].Operations); got != "[UPDATE]" {
		t.Errorf("the rule judges %s, want updates only: a restore creates marked copies", got)
	}
}

// Each part of the rules is needed: without it a table no longer holds.
func TestCopierRulesHarnessCanFail(t *testing.T) {
	pol := copierPolicy(t, "copier-own-copies")
	red := func(what string, mutant *admissionregistrationv1.ValidatingAdmissionPolicy, table []copierWrite) {
		t.Helper()
		if len(wrongCopies(t, compile(mutant, true), table)) == 0 {
			t.Errorf("the table holds with %s", what)
		}
	}
	for i := range pol.Spec.Validations {
		mutant := pol.DeepCopy()
		mutant.Spec.Validations[i].Expression = "true"
		red(fmt.Sprintf("validation %d taken out", i), mutant, ownCopiesTable("Secret"))
	}
	for i, v := range pol.Spec.Variables {
		var values []string
		switch v.Name {
		case "hasSource", "fromList", "empty":
			values = []string{"true", "false"}
		case "mark":
			values = []string{"'True'", "'False'", "''"}
		}
		for _, value := range values {
			mutant := pol.DeepCopy()
			mutant.Spec.Variables[i].Expression = value
			red(v.Name+" = "+value, mutant, append(ownCopiesTable("Secret"), ownCopiesTable("ConfigMap")...))
		}
	}
	mark := copierPolicy(t, "copier-mark")
	mark.Spec.MatchConditions[0].Expression = strings.Replace(mark.Spec.MatchConditions[0].Expression, "request.userInfo.username != '"+copier+"' &&", "", 1)
	red("the copier not let in", mark, markTable())
}

// The rules bind the account the copier runs as.
func TestCopierRulesNameItsAccount(t *testing.T) {
	out, err := reflectorRender.template(t, reflectorChart, "--namespace", "copies", "--name-template", "mirror",
		"--set", "reflector.serviceAccount.name=porter", "--show-only", "templates/copier-own-copies.yaml", "--show-only", "charts/reflector/templates/deployment.yaml")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("serviceAccountName: porter")) || bytes.Count(out, []byte("'"+saPrefix+"copies:porter'")) != 2 {
		t.Errorf("the rules do not name the account of the Deployment:\n%s", out)
	}
}
