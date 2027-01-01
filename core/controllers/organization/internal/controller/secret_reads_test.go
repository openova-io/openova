package controller

// The controller's reads of Secrets against the rights it has: the chart's, and
// those the tree of each Organization brings. The client below answers a read of
// a Secret the way the Kubernetes API does: allowed by a Role, or 403. A new
// read without its rule, and a rule taken away under a read, both fail here.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"text/template"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// controllerRoleFiles are the chart's files with a right of this controller.
var controllerRoleFiles = []string{
	"../../../../../products/catalyst/chart/templates/controllers/organization-controller-clusterrole.yaml",
	"../../../../../products/catalyst/chart/templates/controllers/organization-controller-console-tls-secret-role.yaml",
	"../../../../../products/catalyst/chart/templates/controllers/organization-controller-secrets-role.yaml",
}

// receiverFile names the token Secret of the Receiver sovereign-gitea.
const receiverFile = "../../../../../clusters/_template/sovereign-region/base/receiver.yaml"

// chartSecretRule is one rule for Secrets; an empty namespace is every
// namespace, no names is every name.
type chartSecretRule struct {
	namespace    string
	names, verbs []string
}

func (r chartSecretRule) String() string {
	return fmt.Sprintf("%s %v %v", r.namespace, r.names, r.verbs)
}

// chartSecretRules renders the controller's Role files and returns their rules
// for Secrets. The templates use only the functions given here; another one
// fails the parse.
func chartSecretRules(t *testing.T, federationNamespace string) []chartSecretRule {
	t.Helper()
	funcs := template.FuncMap{
		"include": func(name string, _ any) string {
			if name == "controllers.fullname" {
				return "catalyst-organization-controller"
			}
			return "x: y"
		},
		"dict":    func(...any) map[string]any { return nil },
		"nindent": func(_ int, s string) string { return "\n    " + s },
		"default": func(d, v any) any {
			if v == nil || v == "" {
				return d
			}
			return v
		},
	}
	values := map[string]any{
		"Values": map[string]any{"controllers": map[string]any{"organization": map[string]any{
			"enabled": true, "gitClients": map[string]any{"enabled": true},
			"consoleTLSCertNamespace": nil, "federationSecretNamespace": federationNamespace,
		}}},
		"Release": map[string]any{"Namespace": "catalyst-system"},
	}
	var rules []chartSecretRule
	for _, name := range controllerRoleFiles {
		raw, err := os.ReadFile(filepath.FromSlash(name))
		if err != nil {
			t.Fatal(err)
		}
		tpl, err := template.New(name).Funcs(funcs).Parse(string(raw))
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := tpl.Execute(&out, values); err != nil {
			t.Fatal(err)
		}
		rules = append(rules, secretRulesIn(t, name, out.String())...)
	}
	return rules
}

// secretRulesIn returns the rules for Secrets of the Roles in a file.
func secretRulesIn(t *testing.T, name, text string) (rules []chartSecretRule) {
	t.Helper()
	for _, doc := range regexp.MustCompile(`(?m)^---\s*$`).Split(text, -1) {
		var role struct {
			Kind     string            `json:"kind"`
			Metadata metav1.ObjectMeta `json:"metadata"`
			Rules    []struct {
				APIGroups     []string `json:"apiGroups"`
				Resources     []string `json:"resources"`
				ResourceNames []string `json:"resourceNames"`
				Verbs         []string `json:"verbs"`
			} `json:"rules"`
		}
		if err := yaml.Unmarshal([]byte(doc), &role); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if role.Kind != "Role" && role.Kind != "ClusterRole" {
			continue
		}
		for _, r := range role.Rules {
			core := slices.Contains(r.APIGroups, "") || slices.Contains(r.APIGroups, "*")
			if core && (slices.Contains(r.Resources, "secrets") || slices.Contains(r.Resources, "*")) {
				rules = append(rules, chartSecretRule{role.Metadata.Namespace, r.ResourceNames, r.Verbs})
			}
		}
	}
	return rules
}

// organizationSecretRules are the rules that the controller wrote for itself
// into the repository of the Organization, as Flux applies them from there.
func organizationSecretRules(t *testing.T, gs *giteaServer) (rules []chartSecretRule) {
	t.Helper()
	gs.mu.Lock()
	defer gs.mu.Unlock()
	for key, file := range gs.files {
		if strings.HasSuffix(key, "vcluster/controller-secrets-rbac.yaml") {
			rules = append(rules, secretRulesIn(t, key, string(file.content))...)
		}
	}
	return rules
}

// isSecret is true for a Secret, whole or its metadata alone: the same right.
func isSecret(obj client.Object) bool {
	if meta, ok := obj.(*metav1.PartialObjectMetadata); ok {
		return meta.Kind == "Secret"
	}
	_, ok := obj.(*corev1.Secret)
	return ok
}

// underChartRules wraps a client: a get, list, watch or delete of Secrets that
// no rule allows is refused as the Kubernetes API refuses it. It returns the
// calls, as "verb namespace/name", a refused one with "refused " before it.
func underChartRules(t *testing.T, inner client.Client, rules []chartSecretRule) (client.WithWatch, func() []string) {
	t.Helper()
	return underRules(t, inner, func() []chartSecretRule { return rules })
}

// underRules is underChartRules with rules that change while the test runs.
func underRules(t *testing.T, inner client.Client, rules func() []chartSecretRule) (client.WithWatch, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	judge := func(verb, namespace, name string) error {
		for _, r := range rules() {
			if (r.namespace == "" || r.namespace == namespace) && slices.Contains(r.verbs, verb) &&
				(len(r.names) == 0 || name != "" && slices.Contains(r.names, name)) {
				mu.Lock()
				calls = append(calls, verb+" "+namespace+"/"+name)
				mu.Unlock()
				return nil
			}
		}
		mu.Lock()
		calls = append(calls, "refused "+verb+" "+namespace+"/"+name)
		mu.Unlock()
		return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, name,
			fmt.Errorf("no rule of the chart lets the controller %s the Secret %s/%s", verb, namespace, name))
	}
	ww, ok := inner.(client.WithWatch)
	if !ok {
		t.Fatalf("%T has no Watch", inner)
	}
	wrapped := interceptor.NewClient(ww, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if isSecret(obj) {
				if err := judge("get", key.Namespace, key.Name); err != nil {
					return err
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, secrets := list.(*corev1.SecretList); secrets {
				o := client.ListOptions{}
				o.ApplyOptions(opts)
				if err := judge("list", o.Namespace, ""); err != nil {
					return err
				}
			}
			return c.List(ctx, list, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if isSecret(obj) {
				if err := judge("delete", obj.GetNamespace(), obj.GetName()); err != nil {
					return err
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	return wrapped, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
}

// Exactly these Secrets, by these verbs, and none cluster-wide.
func TestSecretReads_TheChartGivesExactlyTheseRights(t *testing.T) {
	base := []chartSecretRule{
		{"kube-system", nil, []string{"delete"}},
		{"catalyst", []string{"cutover-secondary-kubeconfigs"}, []string{"get"}},
		{"flux-system", []string{"gitea-webhook-token"}, []string{"get"}},
		{"kube-system", []string{"cilium-clustermesh"}, []string{"get"}},
	}
	if got := chartSecretRules(t, ""); fmt.Sprint(got) != fmt.Sprint(base) {
		t.Errorf("the chart gives\n%v, want\n%v", got, base)
	}
	want := append(slices.Clone(base), chartSecretRule{"identity-clients", nil, []string{"get"}})
	if got := chartSecretRules(t, "identity-clients"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("with a federation namespace the chart gives\n%v, want\n%v", got, want)
	}
}

// The step that writes an Organization's console listener into every region,
// and its teardown, find each Secret they read within the chart's rights.
func TestSecretReads_TheConsoleTLSStepStaysWithinTheChart(t *testing.T) {
	fx := newMultiRegionFixture(t, true, true, regionGatewayListeners(9443, 9080))
	// The right on the certificate comes with the Organization's tree.
	rules := append(chartSecretRules(t, ""), chartSecretRule{"kube-system", []string{fx.names.CertName}, []string{"get"}})
	guarded, calls := underChartRules(t, fx.r.Client, rules)
	fx.r.Client = guarded
	ctx := context.Background()

	targets := fx.r.consoleRegionTargets(ctx)
	if len(targets.Undecidable) != 0 || len(targets.Unwired) != 0 || len(targets.Targets) != 2 {
		t.Fatalf("the regions could not be read: %+v", targets)
	}
	if _, err := fx.r.mirrorConsoleOrgCertSecret(ctx, fx.region, fx.names); err != nil {
		t.Errorf("mirror of the certificate: %v", err)
	}
	if _, err := fx.r.deleteOrgWildcardTLSSecret(ctx, fx.names); err != nil {
		t.Errorf("removal of the certificate: %v", err)
	}
	got := calls()
	for _, want := range []string{
		"get kube-system/" + consoleClusterMeshSecretDefaultName,
		"get catalyst/" + consoleSecondaryKubeconfigSecretDefaultName,
		"get kube-system/" + fx.names.CertName,
		"delete kube-system/" + fx.names.CertName,
	} {
		if !slices.Contains(got, want) {
			t.Errorf("the step did not %s; it did %v: the test no longer reaches that read", want, got)
		}
	}
}

// Without its rule the same step says so: the stand-in refuses, and the refusal
// is reported as a region that cannot be judged, never as "one region".
func TestSecretReads_ARefusedReadIsReported(t *testing.T) {
	fx := newMultiRegionFixture(t, true, true, regionGatewayListeners(9443, 9080))
	rules := slices.DeleteFunc(chartSecretRules(t, ""), func(r chartSecretRule) bool { return r.namespace == "catalyst" })
	fx.r.Client, _ = underChartRules(t, fx.r.Client, rules)
	if got := fx.r.consoleRegionTargets(context.Background()); len(got.Undecidable) == 0 {
		t.Errorf("the kubeconfigs of the regions were refused and the step reports %+v", got)
	}
}

// The client secret of an Organization's identity provider is read in the
// namespace the chart's value names, and refused in any other.
func TestSecretReads_TheFederationSecretComesFromItsNamespace(t *testing.T) {
	const own = "identity-clients"
	secret := func(namespace string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "acme-idp"},
			Data: map[string][]byte{"client-secret": []byte("value")}}
	}
	r, _, _ := makeReconciler(t, secret(own), secret("acme"))
	r.Client, _ = underChartRules(t, r.Client, chartSecretRules(t, own))
	ref := orgapi.OrganizationClientSecretRefSpec{Name: "acme-idp"}

	r.FederationSecretNamespace = own
	if got, err := r.readClientSecret(context.Background(), ref); err != nil || got != "value" {
		t.Errorf("read in %s: %q, %v", own, got, err)
	}
	r.FederationSecretNamespace = "acme"
	if _, err := r.readClientSecret(context.Background(), ref); !apierrors.IsForbidden(err) {
		t.Errorf("a read in an Organization's namespace: %v, want the refusal", err)
	}
}

// The token of the Gitea webhook: the Secret the Receiver names is the one the
// chart gives. internal/hooks reads what the Receiver names.
func TestSecretReads_TheReceiversTokenIsTheOneTheChartGives(t *testing.T) {
	raw, err := os.ReadFile(filepath.FromSlash(receiverFile))
	if err != nil {
		t.Fatal(err)
	}
	var receiver struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
		Spec     struct {
			SecretRef struct {
				Name string `json:"name"`
			} `json:"secretRef"`
		} `json:"spec"`
	}
	for _, doc := range regexp.MustCompile(`(?m)^---\s*$`).Split(string(raw), -1) {
		if strings.Contains(doc, "kind: Receiver") {
			if err := yaml.Unmarshal([]byte(doc), &receiver); err != nil {
				t.Fatal(err)
			}
		}
	}
	name := receiver.Spec.SecretRef.Name
	if name == "" {
		t.Fatalf("%s names no token Secret", receiverFile)
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: receiver.Metadata.Namespace, Name: name}}
	r, _, _ := makeReconciler(t, secret)
	guarded, _ := underChartRules(t, r.Client, chartSecretRules(t, ""))
	if err := guarded.Get(context.Background(), client.ObjectKeyFromObject(secret), &corev1.Secret{}); err != nil {
		t.Errorf("the token of the Receiver: %v", err)
	}
}

// An Organization from its making to its end, with the rights the controller has
// at each moment: the chart's alone at first, then those of the Organization's
// tree too, and at the removal, when Flux has pruned the tree, the chart's alone
// again. Nothing is refused once the tree is applied, the Secrets that are read
// are the Organization's own by name, and the removal ends.
func TestSecretReads_AnOrganizationLivesWithinItsRights(t *testing.T) {
	org0 := sampleOrg()
	org0.Spec.TenantPublic.ParentDomain = "omani.homes"
	names, ok := orgConsoleTLSNamesForOrg(org0)
	if !ok {
		t.Fatal("the Organization has no console certificate")
	}
	r, gs, _ := makeReconciler(t, org0,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: names.CertName},
			Data: map[string][]byte{"tls.crt": []byte("c"), "tls.key": []byte("k")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "of-another-program"}})
	chart := chartSecretRules(t, "")
	var fromTree []chartSecretRule
	var calls func() []string
	r.Client, calls = underRules(t, r.Client, func() []chartSecretRule { return append(slices.Clone(chart), fromTree...) })
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}
	for range 2 {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("set up: %v", err)
		}
	}
	if fromTree = organizationSecretRules(t, gs); len(fromTree) != 3 {
		t.Fatalf("the Organization's tree gives %v, want three Secrets", fromTree)
	}
	// The two Secrets that say how many regions there are.
	regions := []string{"get catalyst/" + consoleSecondaryKubeconfigSecretDefaultName, "get kube-system/" + consoleClusterMeshSecretDefaultName}
	since := func(n int, more ...string) (got, want []string) {
		got, want = slices.Clone(calls()[n:]), append(more, regions...)
		slices.Sort(got)
		slices.Sort(want)
		return slices.Compact(got), want
	}
	before := len(calls())
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("with the tree applied: %v", err)
	}
	if got, want := since(before, "get flux-system/tenant-acme-kubeconfig", "get acme/ghcr-pull"); !slices.Equal(got, want) {
		t.Errorf("with the tree applied the pass makes the calls %v, want %v", got, want)
	}
	// What the copy of the certificate into another region reads, and no other.
	region, _, _ := makeReconciler(t)
	if _, err := r.mirrorConsoleOrgCertSecret(context.Background(), region.Client, names); err != nil {
		t.Errorf("the copy of the certificate: %v", err)
	}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "of-another-program"}, &corev1.Secret{}); !apierrors.IsForbidden(err) {
		t.Errorf("a Secret of another program is read: %v", err)
	}
	fromTree = nil
	before = len(calls())
	var org orgapi.Organization
	if err := r.Get(context.Background(), req.NamespacedName, &org); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(context.Background(), &org); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Errorf("removal: %v", err)
		}
	}
	if err := r.Get(context.Background(), req.NamespacedName, &org); !apierrors.IsNotFound(err) {
		t.Errorf("the Organization is not gone: %v", err)
	}
	if got, want := since(before, "delete kube-system/"+names.CertName); !slices.Equal(got, want) {
		t.Errorf("the removal makes the calls %v, want %v", got, want)
	}
}

// An Organization that exists already gets the Role of the provisioning service
// again when the controller's text of it changes: the next reconcile writes the
// file into the Organization's repository, and Flux applies it from there.
func TestSecretReads_AnExistingOrganizationGetsTheNewRole(t *testing.T) {
	r, gs, _ := makeReconciler(t, sampleOrg())
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}
	for range 2 {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	const name = "tenant-acme-kubeconfig"
	written := 0
	gs.mu.Lock()
	for key := range gs.files {
		if strings.HasSuffix(key, "provisioning-rbac.yaml") || strings.HasSuffix(key, "vcluster/kubeconfig-mirror.yaml") {
			gs.files[key] = fileEntry{sha: "older", content: []byte("kind: Role\n")}
			written++
		}
	}
	gs.mu.Unlock()
	if written == 0 {
		t.Fatal("no file of the Organization's repository holds the right: the test no longer reaches it")
	}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	gs.mu.Lock()
	defer gs.mu.Unlock()
	for key, file := range gs.files {
		if !strings.HasSuffix(key, "provisioning-rbac.yaml") && !strings.HasSuffix(key, "vcluster/kubeconfig-mirror.yaml") {
			continue
		}
		if !strings.Contains(string(file.content), `resourceNames: ["`+name+`"]`) {
			t.Errorf("%s was not written again:\n%s", key, file.content)
		}
	}
}
