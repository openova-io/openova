// Package workspacemodule evaluates the admission rule workspace-module-address (CLD-177, contract C6)
// of clusters/_template/infrastructure/admission with the Kubernetes admission CEL evaluator, compiled as
// compilePolicy of k8s.io/apiserver does, after substituting GITOPS_REPO_URL as Flux does. No cluster;
// the workflow remote-key-scope-cel.yaml runs it (see ../remotekeyscope).
package workspacemodule

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/admission"
	plugincel "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/generic"
	"k8s.io/apiserver/pkg/admission/plugin/policy/matching"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
)

const (
	policyName = "workspace-module-address"
	policyFile = "workspace-module-policy.yaml"
	repoRoot   = "../../../.."
	kitBase    = repoRoot + "/clusters/_template/infrastructure/base"
	layerDir   = repoRoot + "/clusters/_template/infrastructure/admission" // the policy's own folder
	providers  = repoRoot + "/clusters/_template/infrastructure/providers" // the Flux Kustomizations of both
	layer      = "infrastructure-admission"
	c5Schema   = repoRoot + "/docs/contracts/c5-upstream-variables.schema.json"
	packs      = repoRoot + "/infra/providers"
	infraNS    = "catalyst-infra"
	otherURL   = "https://git.example.test/team/provider-pack" // not the C5 default
	foreignMod = "git::https://github.com/openova-io/openova//infra/providers/huawei/day2/nodepool?ref=main"
	revision   = "v1.2.3"
)

var (
	gvkWorkspace  = schema.GroupVersionKind{Group: "opentofu.m.upbound.io", Version: "v1beta1", Kind: "Workspace"}
	gvrWorkspace  = gvkWorkspace.GroupVersion().WithResource("workspaces")
	gvkLegacy     = schema.GroupVersionKind{Group: "opentofu.upbound.io", Version: "v1beta1", Kind: "Workspace"}
	objInterfaces = admission.NewObjectInterfacesFromScheme(runtime.NewScheme())
)

// defaultURL is the default of GITOPS_REPO_URL in the C5 schema.
func defaultURL(t *testing.T) string {
	t.Helper()
	u, _, _ := unstructured.NestedString(docs(t, c5Schema, nil)[0], "properties", "GITOPS_REPO_URL", "default")
	if u == "" {
		t.Fatalf("%s gives GITOPS_REPO_URL no default", c5Schema)
	}
	return u
}

// docs decodes every non-empty YAML or JSON document of the file at path,
// after the replacements of fill when it is not nil.
func docs(t *testing.T, path string, fill *strings.Replacer) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	if fill != nil {
		raw = []byte(fill.Replace(string(raw)))
	}
	var out []map[string]any
	for dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096); ; {
		var doc map[string]any
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) && len(out) > 0 {
			return out
		} else if err != nil {
			t.Fatalf("%s is not YAML, or empty: %v", path, err)
		}
		if doc != nil {
			out = append(out, doc)
		}
	}
}

// load reads the policy file with GITOPS_REPO_URL substituted by repoURL, as
// Flux does, and returns the policy with the API server's defaults and its
// binding. Any other dollar sign fails: Flux would substitute or unescape it.
func load(t *testing.T, repoURL string) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	path := filepath.Join(layerDir, policyFile)
	if raw, err := os.ReadFile(filepath.Clean(path)); err != nil || strings.Contains(strings.ReplaceAll(string(raw), "${GITOPS_REPO_URL}", ""), "$") {
		t.Fatalf("%s is unreadable or holds a dollar sign other than ${GITOPS_REPO_URL} (%v)", policyFile, err)
	}
	pol := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	bind := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	kinds := []string{}
	for _, doc := range docs(t, path, strings.NewReplacer("${GITOPS_REPO_URL}", repoURL)) {
		u := unstructured.Unstructured{Object: doc}
		var into any = pol
		if u.GetKind() == "ValidatingAdmissionPolicyBinding" {
			into = bind
		}
		err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(doc, into, true)
		if err != nil || u.GetAPIVersion() != "admissionregistration.k8s.io/v1" || u.GetName() != policyName {
			t.Fatalf("%s %s %s: not admissionregistration.k8s.io/v1 or not named %s (%v)", u.GetAPIVersion(), u.GetKind(), u.GetName(), policyName, err)
		}
		kinds = append(kinds, u.GetKind())
	}
	if !reflect.DeepEqual(kinds, []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"}) || pol.Spec.MatchConstraints == nil {
		t.Fatalf("%s holds %v, want the policy with matchConstraints and its binding", policyFile, kinds)
	}
	// The defaults of the API server (SetDefaults_ValidatingAdmissionPolicy); the policy narrows by none of them and has no matchConditions.
	mc, equivalent := pol.Spec.MatchConstraints, admissionregistrationv1.Equivalent
	if mc.NamespaceSelector != nil || mc.ObjectSelector != nil || mc.MatchPolicy != nil || len(mc.ExcludeResourceRules) > 0 || len(pol.Spec.MatchConditions) > 0 {
		t.Fatalf("%s narrows its match by a selector, a match policy, an exclusion or a match condition: %+v %+v", policyFile, mc, pol.Spec.MatchConditions)
	}
	mc.NamespaceSelector, mc.ObjectSelector, mc.MatchPolicy = &metav1.LabelSelector{}, &metav1.LabelSelector{}, &equivalent
	return pol, bind
}

// compiled is a policy compiled as compilePolicy does it (no matchConditions: no matcher), but in NewExpressions, which checks a new policy.
type compiled struct {
	validator validating.Validator
	errs      []string
}

func compile(pol *admissionregistrationv1.ValidatingAdmissionPolicy, strictCost bool) compiled {
	optionalVars := plugincel.OptionalVariableDeclarations{HasParams: pol.Spec.ParamKind != nil, HasAuthorizer: true, StrictCost: strictCost}
	env, err := plugincel.NewCompositionEnv(plugincel.VariablesTypeName, environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion(), strictCost))
	if err != nil {
		return compiled{errs: []string{"composition environment: " + err.Error()}}
	}
	c := plugincel.NewCompositedCompilerFromTemplate(env)
	var errs []string
	for _, v := range pol.Spec.Variables {
		if res := c.CompileAndStoreVariable(&validating.Variable{Name: v.Name, Expression: v.Expression}, optionalVars, environment.NewExpressions); res.Error != nil {
			errs = append(errs, "variable "+v.Name+": "+res.Error.Error())
		}
	}
	// The policy has no messageExpression (TestPolicyShape), so no message is compiled.
	validations := make([]plugincel.ExpressionAccessor, len(pol.Spec.Validations))
	for i, v := range pol.Spec.Validations {
		cond := &validating.ValidationCondition{Expression: v.Expression, Message: v.Message, Reason: v.Reason}
		if res := c.CompileCELExpression(cond, optionalVars, environment.NewExpressions); res.Error != nil {
			errs = append(errs, "validation "+v.Expression+": "+res.Error.Error())
		}
		validations[i] = cond
	}
	none := c.Compile(nil, optionalVars, environment.NewExpressions)
	return compiled{validator: validating.NewValidator(c.Compile(validations, optionalVars, environment.NewExpressions), nil,
		none, none, pol.Spec.FailurePolicy), errs: errs}
}

// workspace is a namespaced Workspace; an empty source or module leaves the field out.
func workspace(ns, name, source, module string) *unstructured.Unstructured {
	fp := map[string]any{}
	if source != "" {
		fp["source"] = source
	}
	if module != "" {
		fp["module"] = module
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvkWorkspace.GroupVersion().String(), "kind": gvkWorkspace.Kind,
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     map[string]any{"providerConfigRef": map[string]any{"kind": "ClusterProviderConfig", "name": "cloud"}, "forProvider": fp},
	}}
}

func edited(o *unstructured.Unstructured, f func(o *unstructured.Unstructured)) *unstructured.Unstructured {
	c := o.DeepCopy()
	f(c)
	return c
}

func set(field, value string) func(o *unstructured.Unstructured) {
	return func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, value, "spec", "forProvider", field)
	}
}

func module(o *unstructured.Unstructured) string {
	m, _, _ := unstructured.NestedString(o.Object, "spec", "forProvider", "module")
	return m
}

// request is a create of obj (old nil) or an update of old to obj.
type request struct{ obj, old *unstructured.Unstructured }

func create(o *unstructured.Unstructured) request { return request{obj: o} }

func update(old *unstructured.Unstructured, f func(o *unstructured.Unstructured)) request {
	return request{obj: edited(old, f), old: old}
}

// decide evaluates the compiled policy on the request and returns its one decision.
func decide(t testing.TB, c compiled, r request) validating.PolicyDecision {
	t.Helper()
	op, opts, old := admission.Create, runtime.Object(&metav1.CreateOptions{}), runtime.Object(nil)
	if r.old != nil {
		op, opts, old = admission.Update, &metav1.UpdateOptions{}, r.old
	}
	ns := r.obj.GetNamespace()
	attr := admission.NewAttributesRecord(r.obj, old, gvkWorkspace, ns, r.obj.GetName(), gvrWorkspace, "", op, opts, false,
		&user.DefaultInfo{Name: "system:serviceaccount:flux-system:kustomize-controller"})
	versioned := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvkWorkspace, VersionedObject: r.obj, VersionedOldObject: old}
	res := c.validator.Validate(context.Background(), gvrWorkspace, versioned, nil, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		celconfig.RuntimeCELCostBudget, nil)
	if len(res.Decisions) != 1 {
		t.Fatalf("%d decisions, want 1: %+v", len(res.Decisions), res.Decisions)
	}
	return res.Decisions[0]
}

type evalCase struct {
	name  string
	req   request
	admit bool
}

// recorder keeps what check reports instead of failing the test (TestHarnessCanFail).
type recorder struct {
	*testing.T
	errs []string
}

func (r *recorder) Errorf(f string, a ...any) { r.errs = append(r.errs, fmt.Sprintf(f, a...)) }

// check evaluates the cases with and without strict cost enforcement. A
// refusal must come from the rule, not from a failed evaluation (both refuse).
func check(t testing.TB, pol *admissionregistrationv1.ValidatingAdmissionPolicy, cases []evalCase) {
	t.Helper()
	for _, strict := range []bool{false, true} {
		c := compile(pol, strict)
		if len(c.errs) > 0 {
			t.Errorf("the policy does not compile:\n  %s", strings.Join(c.errs, "\n  "))
			return
		}
		for _, tc := range cases {
			d := decide(t, c, tc.req)
			switch {
			case d.Evaluation == validating.EvalError:
				t.Errorf("%s: the evaluation failed (%s), so every such request is refused", tc.name, d.Message)
			case tc.admit && (d.Action != validating.ActionAdmit || d.Evaluation != validating.EvalAdmit):
				t.Errorf("%s: refused, want admitted: %s", tc.name, d.Message)
			case !tc.admit && (d.Action != validating.ActionDeny || d.Message != pol.Spec.Validations[0].Message):
				t.Errorf("%s: %s with message %q, want refused with the policy's message", tc.name, d.Action, d.Message)
			}
		}
	}
}

// kitCanary is the kit's canary Workspace catalyst-infra/state-canary.
func kitCanary(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	for _, doc := range docs(t, filepath.Join(kitBase, "state-canary.yaml"), nil) {
		o := &unstructured.Unstructured{Object: doc}
		if o.GroupVersionKind() == gvkWorkspace && o.GetNamespace() == infraNS && o.GetName() == "state-canary" &&
			strings.Contains(module(o), `input = "cld-g05-plaintext-marker"`) {
			return o
		}
	}
	t.Fatalf("state-canary.yaml holds no Workspace %s/state-canary with the marker cld-g05-plaintext-marker", infraNS)
	return nil
}

// changedMarker is the canary's module with one letter of its marker changed.
var changedMarker = func(o *unstructured.Unstructured) {
	set("module", strings.Replace(module(o), "cld-g05-plaintext-marker", "cld-g05-plaintext-markes", 1))(o)
}

// TestPolicyShape: Deny alone, failurePolicy Fail, no parameter, one rule
// whose message names the substituted address.
func TestPolicyShape(t *testing.T) {
	u := defaultURL(t)
	pol, bind := load(t, u)
	if pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("the failure policy is %v, want Fail", pol.Spec.FailurePolicy)
	}
	if pol.Spec.ParamKind != nil || bind.Spec.ParamRef != nil {
		t.Errorf("the policy or its binding reads a parameter (paramKind %v, paramRef %v)", pol.Spec.ParamKind, bind.Spec.ParamRef)
	}
	if bind.Spec.PolicyName != policyName || bind.Spec.MatchResources != nil ||
		!reflect.DeepEqual(bind.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Errorf("the binding is %+v, want policy %s, Deny alone, no narrower match", bind.Spec, policyName)
	}
	if v := pol.Spec.Validations; len(v) != 1 || v[0].MessageExpression != "" || !strings.Contains(v[0].Message, "git::"+u+"//infra/providers/<pack>/day2/<unit>") {
		t.Errorf("want one validation, no messageExpression, a message naming git::%s//infra/providers/<pack>/day2/<unit>: %+v", u, v)
	}
}

// TestCombinations: every module form × namespace × name, created. A unit is
// admitted in every cell, the base and the canary each in one; every other
// cell is refused.
func TestCombinations(t *testing.T) {
	u := defaultURL(t)
	pol, _ := load(t, u)
	unit := "git::" + u + "//infra/providers/huawei/day2/nodepool?ref=" + revision
	base := "git::" + u + "//infra/providers/huawei?ref=" + revision
	canary := module(kitCanary(t))
	forms := []struct{ name, source, module string }{
		{"unit module", "Remote", unit}, {"base module", "Remote", base}, {"inline canary", "Inline", canary},
		{"unit address, source Inline", "Inline", unit}, {"base address, source Inline", "Inline", base},
		{"canary text, source Remote", "Remote", canary}, {"unit address, source Flux", "Flux", unit},
		{"unit of another repository", "Remote", foreignMod}, {"source absent", "", unit}, {"module absent", "Remote", ""}, {"both absent", "", ""},
	}
	admitted := map[string]bool{"base module in catalyst-infra/sovereign-base": true, "inline canary in catalyst-infra/state-canary": true}
	var cases []evalCase
	for _, f := range forms {
		for _, ns := range []string{infraNS, "crossplane-system", "acme"} {
			for _, n := range []string{"sovereign-base", "state-canary", "np"} {
				name := f.name + " in " + ns + "/" + n
				cases = append(cases, evalCase{name, create(workspace(ns, n, f.source, f.module)), f.name == "unit module" || admitted[name]})
			}
		}
	}
	if len(cases) != 99 {
		t.Fatalf("%d cases, want 99", len(cases))
	}
	check(t, pol, cases)
}

// TestAddresses: addresses that try to leave the pack's unit folder or the
// region's own repository.
func TestAddresses(t *testing.T) {
	u := defaultURL(t)
	pol, _ := load(t, u)
	p := "git::" + u + "//infra/providers/"
	remote := func(ns, name, module string) request { return create(workspace(ns, name, "Remote", module)) }
	check(t, pol, []evalCase{
		{"a unit without a ref", remote("acme", "np", p+"local/day2/nodepool"), true},
		{"a unit with more query parameters", remote("acme", "np", p+"huawei/day2/nodepool?ref="+revision+"&depth=1"), true},
		{"segments with digits, - and _", remote("acme", "np", p+"pack-2/day2/node_pool"), true},
		{"/day2/ only in the ref", remote("acme", "np", p+"huawei?ref=x/day2/y"), false},
		{"the base module under another name", remote(infraNS, "np", p+"huawei?ref="+revision), false},
		{"day2 not right after the pack", remote("acme", "np", p+"huawei/nodepool/day2"), false},
		{"day2 itself", remote("acme", "np", p+"huawei/day2"), false},
		{"a folder below the unit", remote("acme", "np", p+"huawei/day2/nodepool/sub"), false},
		{"a .. segment as the unit", remote("acme", "np", p+"huawei/day2/.."), false},
		{"a .. segment as the pack", remote("acme", "np", p+"../day2/nodepool"), false},
		{"a . segment", remote("acme", "np", p+"huawei/day2/."), false},
		{"an empty unit segment", remote("acme", "np", p+"huawei/day2/?ref=v1"), false},
		{"a glob", remote("acme", "np", p+"huawei/day2/*"), false},
		{"a percent-encoded segment", remote("acme", "np", p+"huawei/day2/%2e%2e"), false},
		{"a dot inside a segment", remote("acme", "np", p+"huawei/day2/node.pool"), false},
		{"an upper-case letter inside a segment", remote("acme", "np", p+"huawei/day2/nodePool"), false},
		{"a segment beginning with -", remote("acme", "np", p+"huawei/day2/-x"), false},
		{"a pack folder beginning with _", remote("acme", "np", p+"_shared/day2/nodepool"), false},
		{"the base path .. in catalyst-infra", remote(infraNS, "sovereign-base", p+".."), false},
		{"the base path . in catalyst-infra", remote(infraNS, "sovereign-base", p+"."), false},
		{"an upper-case base pack in catalyst-infra", remote(infraNS, "sovereign-base", p+"Huawei"), false},
		{"a dotted base pack in catalyst-infra", remote(infraNS, "sovereign-base", p+"hua.wei"), false},
		{"the bare prefix as the base", remote(infraNS, "sovereign-base", p), false},
		{"a base path below the pack", remote(infraNS, "sovereign-base", p+"huawei/workspaces"), false},
		{"a repository whose name only begins like the region's", remote("acme", "np", "git::"+u+"-evil//infra/providers/huawei/day2/nodepool"), false},
		{"the repository without the git:: getter", remote("acme", "np", u+"//infra/providers/huawei/day2/nodepool"), false},
		{"another getter before the address", remote("acme", "np", "s3::"+p+"day2/nodepool"), false},
		{"the address inside another address", remote("acme", "np", "git::https://evil.example/x?y="+p+"huawei/day2/nodepool"), false},
		{"another Sovereign's repository", remote("acme", "np", "git::"+otherURL+"//infra/providers/huawei/day2/nodepool"), false},
		{"another folder of the repository", remote("acme", "np", "git::"+u+"//clusters/day2/nodepool"), false},
	})
	// The rule follows GITOPS_REPO_URL; it does not carry the C5 default as a literal.
	pol, _ = load(t, otherURL)
	check(t, pol, []evalCase{
		{"a unit of the substituted repository", remote("acme", "np", "git::"+otherURL+"//infra/providers/huawei/day2/nodepool"), true},
		{"a unit of the C5 default repository", remote("acme", "np", p+"huawei/day2/nodepool"), false},
	})
}

// TestUpdates: an update that keeps source and module is admitted whatever they are; one that
// changes either is judged. An absent name, spec or field, new or old, is never an evaluation error.
func TestUpdates(t *testing.T) {
	u := defaultURL(t)
	pol, _ := load(t, u)
	unitMod := "git::" + u + "//infra/providers/huawei/day2/nodepool?ref=" + revision
	unit := workspace("acme", "np", "Remote", unitMod)
	foreign := workspace("acme", "np", "Remote", foreignMod)
	inline := workspace("acme", "np", "Inline", `resource "terraform_data" "x" {}`)
	finalize := func(o *unstructured.Unstructured) {
		o.SetFinalizers([]string{"finalizer.managedresource.crossplane.io"})
	}
	without := func(o *unstructured.Unstructured, field ...string) *unstructured.Unstructured {
		return edited(o, func(o *unstructured.Unstructured) { unstructured.RemoveNestedField(o.Object, field...) })
	}
	check(t, pol, []evalCase{
		{"the canary without a name", create(without(kitCanary(t), "metadata", "name")), false},
		{"the base without a name", create(without(workspace(infraNS, "sovereign-base", "Remote", "git::"+u+"//infra/providers/huawei"), "metadata", "name")), false},
		{"a Workspace without spec gains a finalizer", update(without(unit, "spec"), finalize), true},
		{"a Workspace without forProvider gains a finalizer", update(without(unit, "spec", "forProvider"), finalize), true},
		{"a Workspace without source and module gains a finalizer", update(workspace("acme", "np", "", ""), finalize), true},
		{"a unit gains a finalizer", update(unit, finalize), true},
		{"a Workspace of another repository from before the rule drops its finalizer", update(edited(foreign, finalize), func(o *unstructured.Unstructured) { o.SetFinalizers(nil) }), true},
		{"an inline Workspace from before the rule gains a finalizer", update(inline, finalize), true},
		{"the canary gains a finalizer", update(kitCanary(t), finalize), true},
		{"a unit moves to another repository", update(unit, set("module", foreignMod)), false},
		{"a unit keeps its address and becomes Inline", update(unit, set("source", "Inline")), false},
		{"a Workspace of another repository moves to a unit", update(foreign, set("module", unitMod)), true},
		{"an inline Workspace changes its text", update(inline, set("module", `resource "terraform_data" "y" {}`)), false},
		{"the canary changes its marker", update(kitCanary(t), changedMarker), false},
	})
}

// applied lists the files that a build of dir reads, each entry of the
// resources of its kustomization.yaml in order, a folder through its own.
func applied(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	entries, _, _ := unstructured.NestedStringSlice(docs(t, filepath.Join(dir, "kustomization.yaml"), nil)[0], "resources")
	for _, e := range entries {
		if st, err := os.Stat(filepath.Join(dir, e)); err == nil && st.IsDir() {
			out = append(out, applied(t, filepath.Join(dir, e))...)
		} else {
			out = append(out, filepath.Join(dir, e))
		}
	}
	return out
}

// TestLayer: the policy and its binding, known by kind and name, are the
// objects of their own Flux Kustomization alone, which the providers tree
// applies on the source of infrastructure-config with prune and wait;
// infrastructure-config depends on it; no other Kustomization of the layer
// (infrastructure-providers included) applies either object, so none that
// applies the canary does; and the one substitution source of the
// Kustomization leaves no variable in the policy.
func TestLayer(t *testing.T) {
	ks := map[string]map[string]any{}
	for _, f := range append(applied(t, providers), repoRoot+"/clusters/_template/root/base-primary/infrastructure-providers.yaml") {
		for _, doc := range docs(t, f, nil) {
			if o := (unstructured.Unstructured{Object: doc}); o.GetKind() == "Kustomization" && o.GetNamespace() == "flux-system" {
				ks[o.GetName()] = doc
			}
		}
	}
	adm, cfg := ks[layer], ks["infrastructure-config"]
	if adm == nil || cfg == nil || ks["infrastructure-providers"] == nil {
		t.Fatalf("the layer has the Flux Kustomizations %v, want %s, infrastructure-config and infrastructure-providers", slices.Sorted(maps.Keys(ks)), layer)
	}
	spec := func(o map[string]any, f ...string) any {
		v, _, _ := unstructured.NestedFieldNoCopy(o, append([]string{"spec"}, f...)...)
		return v
	}
	if !reflect.DeepEqual(spec(adm, "sourceRef"), spec(cfg, "sourceRef")) || spec(adm, "prune") != true || spec(adm, "wait") != true {
		t.Errorf("%s: source %v, prune %v, wait %v; want the source of infrastructure-config %v, prune and wait", layer, spec(adm, "sourceRef"), spec(adm, "prune"), spec(adm, "wait"), spec(cfg, "sourceRef"))
	}
	deps, _ := spec(cfg, "dependsOn").([]any) // by name alone: a readyExpr would replace the check of the same revision
	if !slices.ContainsFunc(deps, func(d any) bool { return reflect.DeepEqual(d, map[string]any{"name": layer}) }) {
		t.Errorf("infrastructure-config depends on %v, not on %s", deps, layer)
	}
	objs := map[string][]string{} // a Kustomization: the kind/name of every object its build reads, whatever the file
	for name, k := range ks {
		for _, f := range applied(t, filepath.Join(repoRoot, fmt.Sprint(spec(k, "path")))) {
			for _, doc := range docs(t, f, nil) {
				o := unstructured.Unstructured{Object: doc}
				objs[name] = append(objs[name], o.GetKind()+"/"+o.GetName())
			}
		}
	}
	vap, bind, canary := "ValidatingAdmissionPolicy/"+policyName, "ValidatingAdmissionPolicyBinding/"+policyName, "Workspace/state-canary"
	if got := slices.Sorted(slices.Values(objs[layer])); !slices.Equal(got, []string{vap, bind}) || !slices.Contains(objs["infrastructure-config"], canary) {
		t.Errorf("%s applies %v; want the policy and its binding once and nothing else, and infrastructure-config the canary", layer, got)
	}
	for name, o := range objs {
		if owns := slices.Contains(o, vap) || slices.Contains(o, bind); name != layer && owns {
			t.Errorf("%s applies the policy or its binding too, two owners of one object (with the canary: %v)", name, slices.Contains(o, canary))
		}
	}
	policy := filepath.Join(layerDir, policyFile)
	raw, err := os.ReadFile(filepath.Clean(policy))
	from, _ := spec(adm, "postBuild", "substituteFrom").([]any)
	if sub := spec(adm, "postBuild", "substitute"); sub != nil { // it would win over substituteFrom, GITOPS_REPO_URL included
		t.Errorf("%s substitutes %v inline; want sovereign-variables its one source", layer, sub)
	}
	if err == nil && reflect.DeepEqual(from, []any{map[string]any{"kind": "ConfigMap", "name": "sovereign-variables"}}) {
		keys, _, _ := unstructured.NestedMap(docs(t, c5Schema, nil)[0], "properties") // the keys of sovereign-variables
		for k := range keys {
			raw = bytes.ReplaceAll(raw, []byte("${"+k+"}"), []byte("x"))
		}
	}
	if err != nil || bytes.Contains(raw, []byte("${")) {
		t.Errorf("%s substitutes from %v; the policy keeps a variable (%v)", layer, from, err)
	}
}

// TestKit: the Workspaces that the kit and the provider packs commit are
// admitted where they are committed; moved out of catalyst-infra, the canary
// and the base are refused and a unit is not.
func TestKit(t *testing.T) {
	u := defaultURL(t)
	pol, _ := load(t, u)
	canary := kitCanary(t)
	toAcme := func(o *unstructured.Unstructured) { o.SetNamespace("acme") }
	cases := []evalCase{
		{"the kit's canary", create(canary), true},
		{"the kit's canary in another namespace", create(edited(canary, toAcme)), false},
		{"the kit's canary under another name", create(edited(canary, func(o *unstructured.Unstructured) { o.SetName("canary-2") })), false},
		{"the kit's canary with its marker changed", create(edited(canary, changedMarker)), false},
	}
	paths, _ := filepath.Glob(filepath.Join(packs, "*", "workspaces", "*.yaml")) // the pattern is valid; seen counts the files
	fill := strings.NewReplacer("${GITOPS_REPO_URL}", u, "${GITOPS_REVISION}", revision,
		"__NAME__", "np-a1b2", "__FLAVOR__", "s6.large.2", "__REPLICAS__", "2", "__ZONE__", "zone-a")
	seen := map[bool]int{} // by "is the base"
	for _, path := range paths {
		rel, _ := filepath.Rel(packs, path)
		for _, doc := range docs(t, path, fill) {
			o := &unstructured.Unstructured{Object: doc}
			if o.GroupVersionKind() != gvkWorkspace {
				continue
			}
			if m := module(o); m == "" || strings.Contains(m, "${") {
				t.Fatalf("%s: the module address %q is empty or not substituted", rel, m)
			}
			isBase := o.GetName() == "sovereign-base"
			seen[isBase]++
			cases = append(cases, evalCase{rel, create(o), true}, evalCase{rel + " moved to namespace acme", create(edited(o, toAcme)), !isBase})
		}
	}
	if seen[true] == 0 || seen[false] == 0 {
		t.Fatalf("the packs commit %d base and %d unit Workspaces; the test needs one of each at least", seen[true], seen[false])
	}
	check(t, pol, cases)
}

// TestMatches: the API server's matcher sends to the policy a create or an
// update of a namespaced Workspace; not a delete, not its status, not the
// cluster-scoped Workspace of opentofu.upbound.io that every CloudAdoption
// composes, not another kind of the group, namespaced or not.
func TestMatches(t *testing.T) {
	pol, _ := load(t, defaultURL(t))
	m := generic.NewPolicyMatcher(matching.NewMatcher(nil, nil))
	acc := validating.NewValidatingAdmissionPolicyAccessor(pol)
	gv := gvkWorkspace.GroupVersion()
	for _, c := range []struct {
		name, res, sub, ns string
		op                 admission.Operation
		gvk                schema.GroupVersionKind
		match              bool
	}{
		{"create a Workspace", "workspaces", "", "acme", admission.Create, gvkWorkspace, true},
		{"update a Workspace in catalyst-infra", "workspaces", "", infraNS, admission.Update, gvkWorkspace, true},
		{"update a Workspace's status", "workspaces", "status", "acme", admission.Update, gvkWorkspace, false},
		{"a request without a namespace on workspaces of opentofu.m.upbound.io", "workspaces", "", "", admission.Create, gvkWorkspace, false},
		{"delete a Workspace", "workspaces", "", "acme", admission.Delete, gvkWorkspace, false},
		{"create a cluster-scoped Workspace of opentofu.upbound.io", "workspaces", "", "", admission.Create, gvkLegacy, false},
		{"update a cluster-scoped Workspace of opentofu.upbound.io", "workspaces", "", "", admission.Update, gvkLegacy, false},
		{"create a namespaced workspaces object of opentofu.upbound.io", "workspaces", "", "acme", admission.Create, gvkLegacy, false},
		{"create a ClusterProviderConfig", "clusterproviderconfigs", "", "", admission.Create, gv.WithKind("ClusterProviderConfig"), false},
		{"create a ProviderConfig in a namespace", "providerconfigs", "", "acme", admission.Create, gv.WithKind("ProviderConfig"), false},
		{"update a ProviderConfigUsage in catalyst-infra", "providerconfigusages", "", infraNS, admission.Update, gv.WithKind("ProviderConfigUsage"), false},
	} {
		o := workspace(c.ns, "np", "Remote", "x")
		o.SetGroupVersionKind(c.gvk)
		attr := admission.NewAttributesRecord(o, nil, c.gvk, c.ns, "np", c.gvk.GroupVersion().WithResource(c.res), c.sub, c.op, nil, false, &user.DefaultInfo{Name: "admin"})
		if got, _, _, err := m.DefinitionMatches(attr, objInterfaces, acc); err != nil || got != c.match {
			t.Errorf("%s: matched %t (%v), want %t", c.name, got, err, c.match)
		}
	}
}

// TestHarnessCanFail: check reports each way a rule can be wrong: it admits
// too much, refuses too much, fails its evaluation or does not compile.
func TestHarnessCanFail(t *testing.T) {
	pol, _ := load(t, defaultURL(t))
	rule := pol.Spec.Validations[0].Expression
	for expr, want := range map[string]string{
		"true":                               "want refused with the policy's message",
		rule:                                 "refused, want admitted", // the case wants this one admitted
		"object.spec.forProvider.nope == ''": "the evaluation failed",
		"variables.unit ||":                  "the policy does not compile",
	} {
		p, r := pol.DeepCopy(), &recorder{T: t}
		p.Spec.Validations[0].Expression = expr
		check(r, p, []evalCase{{"another repository", create(workspace("acme", "np", "Remote", foreignMod)), expr == rule}})
		if len(r.errs) == 0 || !strings.Contains(r.errs[0], want) {
			t.Errorf("rule %q: check reported %q, want %q first", expr, r.errs, want)
		}
	}
}
