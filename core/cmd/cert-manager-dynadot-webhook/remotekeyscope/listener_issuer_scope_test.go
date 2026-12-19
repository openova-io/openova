package remotekeyscope

// The admission rule openbao-listener-issuer-scope of bp-openbao (SEC-330):
// ClusterIssuer openbao-listener-ca signs only in the store's own namespace.
// Evaluated like the remote-key rule, on a render of platform/openbao/chart.

import (
	"bytes"
	"os/exec"
	"slices"
	"sync"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
)

const (
	issuerScopePolicy = "openbao-listener-issuer-scope"
	// openbaoChart is bp-openbao, from the folder of this package.
	openbaoChart = "../../../../platform/openbao/chart"
	listenerCA   = "openbao-listener-ca"
	// helmDep is the tree's one entry point for building dependencies: it
	// defines the upstream chart's http repository when a Chart.lock names it.
	helmDep = "../../../../scripts/helm-dep.sh"
)

// bp-openbao includes the upstream chart as a dependency, and charts/ is
// gitignored: the render needs it built once.
var (
	openbaoDepsOnce sync.Once
	openbaoDepsOut  []byte
	openbaoDepsErr  error
)

// renderIssuerScope renders the rule of bp-openbao released into ns.
func renderIssuerScope(t *testing.T, ns string) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	cmd := exec.Command("helm", "template", "openbao", openbaoChart, "--namespace", ns, "--show-only", "templates/listener-issuer-scope.yaml")
	if cmd.Err != nil {
		t.Fatalf("helm is not on PATH; this test renders the chart with it: %v", cmd.Err)
	}
	openbaoDepsOnce.Do(func() {
		openbaoDepsOut, openbaoDepsErr = exec.Command("sh", helmDep, "build", openbaoChart).CombinedOutput()
	})
	if openbaoDepsErr != nil {
		t.Fatalf("sh %s build %s: %v\n%s", helmDep, openbaoChart, openbaoDepsErr, openbaoDepsOut)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd.String(), err, stderr.String())
	}
	return decodeNamed(t, out, issuerScopePolicy)
}

// certObject is a Certificate or a CertificateRequest in ns of the issuer
// issuerKind/issuerName; an empty issuerKind leaves the kind out (an Issuer to
// cert-manager), an empty issuerName leaves the issuerRef out.
func certObject(kind, ns, issuerKind, issuerName string) *unstructured.Unstructured {
	spec := map[string]any{}
	if issuerName != "" {
		ref := map[string]any{"name": issuerName, "group": "cert-manager.io"}
		if issuerKind != "" {
			ref["kind"] = issuerKind
		}
		spec["issuerRef"] = ref
	}
	if kind == "Certificate" {
		spec["secretName"] = "probe"
		spec["dnsNames"] = []any{"openbao.openbao.svc", "openbao.openbao.svc.cluster.local"}
	} else {
		spec["request"] = "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURSBSRVFVRVNULS0tLS0K"
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": kind,
		"metadata": map[string]any{"name": "probe", "namespace": ns},
		"spec":     spec,
	}}
}

// TestListenerIssuerScopeEvaluates evaluates the render released into
// namespace openbao, with and without strict cost enforcement.
func TestListenerIssuerScopeEvaluates(t *testing.T) {
	pol, bind := renderIssuerScope(t, "openbao")
	if pol.Spec.ParamKind != nil || bind.Spec.ParamRef != nil {
		t.Fatalf("the policy or its binding reads a parameter: %+v %+v", pol.Spec.ParamKind, bind.Spec.ParamRef)
	}
	if bind.Spec.PolicyName != issuerScopePolicy || !slices.Equal(bind.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Fatalf("the binding names %q with actions %v, want %q with Deny", bind.Spec.PolicyName, bind.Spec.ValidationActions, issuerScopePolicy)
	}
	if len(pol.Spec.Validations) != 1 || pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Fatalf("%d validations and failurePolicy %v, want 1 and Fail", len(pol.Spec.Validations), pol.Spec.FailurePolicy)
	}
	cases := []evalCase{
		{"a Certificate for the store's name in another namespace is refused", certObject("Certificate", "team-a", "ClusterIssuer", listenerCA), false},
		{"the same Certificate in the store's namespace is admitted", certObject("Certificate", "openbao", "ClusterIssuer", listenerCA), true},
		{"a CertificateRequest of the issuer in another namespace is refused", certObject("CertificateRequest", "team-a", "ClusterIssuer", listenerCA), false},
		{"a CertificateRequest of the issuer in the store's namespace is admitted", certObject("CertificateRequest", "openbao", "ClusterIssuer", listenerCA), true},
		{"a Certificate of another ClusterIssuer is admitted", certObject("Certificate", "team-a", "ClusterIssuer", "openbao-internal"), true},
		{"a namespaced Issuer of the same name is admitted", certObject("Certificate", "team-a", "Issuer", listenerCA), true},
		{"an issuerRef without a kind is an Issuer and is admitted", certObject("Certificate", "team-a", "", listenerCA), true},
		{"a Certificate without an issuerRef is admitted", certObject("Certificate", "team-a", "", ""), true},
	}
	for _, strict := range []bool{false, true} {
		name := "strictCost=false"
		if strict {
			name = "strictCost=true"
		}
		t.Run(name, func(t *testing.T) {
			check(t, compile(pol, strict), cases, pol.Spec.Validations[0].Message)
		})
	}
}

// TestListenerIssuerScopeFollowsTheRelease: the store's namespace is the
// release's, not a constant of the rule.
func TestListenerIssuerScopeFollowsTheRelease(t *testing.T) {
	pol, _ := renderIssuerScope(t, "vault-x")
	check(t, compile(pol, true), []evalCase{
		{"a Certificate of the issuer in the release namespace is admitted", certObject("Certificate", "vault-x", "ClusterIssuer", listenerCA), true},
		{"a Certificate of the issuer in namespace openbao is refused", certObject("Certificate", "openbao", "ClusterIssuer", listenerCA), false},
	}, pol.Spec.Validations[0].Message)
}

// TestListenerIssuerScopeHarnessCanFail: an open rule admits the foreign
// Certificate, and a rule that does not compile refuses as an evaluation error.
func TestListenerIssuerScopeHarnessCanFail(t *testing.T) {
	pol, _ := renderIssuerScope(t, "openbao")
	foreign := certObject("Certificate", "team-a", "ClusterIssuer", listenerCA)

	open := pol.DeepCopy()
	open.Spec.Validations[0].Expression = "true"
	c := compile(open, true)
	if len(c.errs) > 0 {
		t.Fatalf("the open rule does not compile: %v", c.errs)
	}
	if d := decide(t, c, foreign); d.Action != validating.ActionAdmit {
		t.Fatalf("a rule that admits everything refused the foreign Certificate: %+v", d)
	}

	broken := pol.DeepCopy()
	broken.Spec.Variables[0].Expression += " &&"
	c = compile(broken, true)
	if len(c.errs) == 0 {
		t.Fatalf("a variable ending in && compiled")
	}
	if d := decide(t, c, foreign); d.Action != validating.ActionDeny || d.Evaluation != validating.EvalError {
		t.Fatalf("a rule that does not compile was not an evaluation error that refuses: %+v", d)
	}
}
