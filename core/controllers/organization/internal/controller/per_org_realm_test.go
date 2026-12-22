// per_org_realm_test.go — the realm profile step of the Organization
// reconcile: the Keycloak chart's ConfigMap parses into the profile, a
// malformed profile is refused with a sentence naming the fault, and the
// reconcile applies the profile only to an Organization that asks for it.
package controller

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// chartRealmProfilePath is the Keycloak chart's template of the open-banking
// realm profile, read so the tests parse the data the chart ships.
const chartRealmProfilePath = "../../../../../platform/keycloak/chart/templates/fapi-realm-profile.yaml"

// chartRealmProfileData returns the data of the ConfigMap the Keycloak chart
// renders with keycloak.fapi.enabled true, in the namespace keycloak.
func chartRealmProfileData(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(chartRealmProfilePath)
	if err != nil {
		t.Fatalf("read the chart's realm profile: %v", err)
	}
	const open, end = "{{- if .Values.keycloak.fapi.enabled }}\n", "{{- end }}"
	text := string(raw)
	i, j := strings.Index(text, open), strings.LastIndex(text, end)
	if i < 0 || j < i {
		t.Fatalf("%s holds no block %q ... %q", chartRealmProfilePath, open, end)
	}
	body := strings.ReplaceAll(text[i+len(open):j], "{{ .Release.Namespace }}", "keycloak")
	if strings.Contains(body, "{{") {
		t.Fatalf("%s holds a template action this test does not render:\n%s", chartRealmProfilePath, body)
	}
	var cm corev1.ConfigMap
	if err := yaml.UnmarshalStrict([]byte(body), &cm); err != nil {
		t.Fatalf("%s is not a ConfigMap: %v", chartRealmProfilePath, err)
	}
	if cm.Name != realmProfileConfigMapPrefix+"open-banking" || cm.Namespace != realmProfileNamespace {
		t.Fatalf("the chart renders the ConfigMap %s/%s, the controller reads %s/%s",
			cm.Namespace, cm.Name, realmProfileNamespace, realmProfileConfigMapPrefix+"open-banking")
	}
	if len(cm.Data) != 4 {
		t.Fatalf("the chart's realm profile holds %d keys, want 4: %v", len(cm.Data), cm.Data)
	}
	return cm.Data
}

// chartRealmProfileConfigMap is the chart's ConfigMap as a cluster object.
func chartRealmProfileConfigMap(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "keycloak", Name: "realm-profile-open-banking"},
		Data:       chartRealmProfileData(t),
	}
}

func TestParseRealmProfile_ChartProfile(t *testing.T) {
	t.Parallel()
	got, err := parseRealmProfile("open-banking", chartRealmProfileData(t))
	if err != nil {
		t.Fatalf("parse the chart's realm profile: %v", err)
	}
	inToken := map[string]string{"include.in.token.scope": "true", "display.on.consent.screen": "false"}
	want := RealmProfile{
		Name: "open-banking",
		ClientProfiles: []KCClientProfile{{
			Name:        "open-banking",
			Description: "PKCE with S256 for pushed authorisation requests",
			Executors: []KCPolicyComponent{{
				Executor: "pkce-enforcer", Configuration: map[string]any{"auto-configure": "true"},
			}},
		}},
		ClientPolicies: []KCClientPolicy{{
			Name:        "open-banking",
			Description: "FAPI 1.0 Advanced for the clients of third parties",
			Enabled:     true,
			Conditions: []KCPolicyComponent{{
				Condition: "client-roles", Configuration: map[string]any{"roles": []any{"open-banking-third-party"}},
			}},
			Profiles: []string{"fapi-1-advanced", "open-banking"},
		}},
		ClientScopes: []KCClientScope{
			{Name: "accounts", Description: "Read the accounts a customer consented to", Protocol: "openid-connect", Attributes: inToken},
			{Name: "payments", Description: "Make the payments a customer consented to", Protocol: "openid-connect", Attributes: inToken},
			{Name: "fundsconfirmations", Description: "Confirm the funds of an account a customer consented to", Protocol: "openid-connect", Attributes: inToken},
		},
		BrowserFlow: KCFlow{
			Alias:       "fapi browser",
			Description: "Identify the customer, then the consent step",
			Steps: []KCFlowStep{
				{Flow: "fapi identify", Requirement: "REQUIRED", Steps: []KCFlowStep{
					{Authenticator: "auth-cookie", Requirement: "ALTERNATIVE"},
					{Flow: "fapi forms", Requirement: "ALTERNATIVE", Steps: []KCFlowStep{
						{Authenticator: "auth-username-password-form", Requirement: "REQUIRED"},
					}},
				}},
				// The provider id of the consent step's authenticator factory
				// (platform/keycloak/extensions/fapi-consent).
				{Authenticator: "fapi-consent", Requirement: "REQUIRED"},
			},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the chart's realm profile parsed into\n%+v\nwant\n%+v", got, want)
	}
	// They are the scopes a partner's client names.
	names := []string{}
	for _, s := range got.ClientScopes {
		names = append(names, s.Name)
	}
	if !reflect.DeepEqual(names, partnerProductScopes) {
		t.Errorf("the profile holds the client scopes %v, a partner's client names %v", names, partnerProductScopes)
	}
}

func TestParseRealmProfile(t *testing.T) {
	t.Parallel()
	const flowPrefix = "the realm profile open-banking: browser-flow.json: "
	cases := []struct {
		name string
		key  string // the key the case replaces; "" leaves the chart's data
		val  string // the key's value; "-" removes the key
		want string // the error; "" parses
	}{
		{name: "the chart's data", want: ""},
		{name: "an empty list of profiles is a list", key: "client-profiles.json", val: `{"profiles": []}`},
		{name: "every requirement Keycloak accepts", key: "browser-flow.json",
			val: `{"alias": "x", "steps": [{"authenticator": "a", "requirement": "REQUIRED"},
				{"authenticator": "b", "requirement": "ALTERNATIVE"}, {"authenticator": "c", "requirement": "DISABLED"},
				{"flow": "y", "requirement": "CONDITIONAL", "steps": [{"authenticator": "d", "requirement": "REQUIRED"}]}]}`},
		{name: "a sub-flow with no steps", key: "browser-flow.json",
			val: `{"alias": "x", "steps": [{"flow": "y", "requirement": "REQUIRED"}]}`},
		{name: "no client profiles", key: "client-profiles.json", val: "-",
			want: "the realm profile open-banking holds no key client-profiles.json"},
		{name: "no client policies", key: "client-policies.json", val: "-",
			want: "the realm profile open-banking holds no key client-policies.json"},
		{name: "no client scopes", key: "client-scopes.json", val: "-",
			want: "the realm profile open-banking holds no key client-scopes.json"},
		{name: "no list of client scopes", key: "client-scopes.json", val: `{}`,
			want: "the realm profile open-banking: client-scopes.json holds no list clientScopes"},
		{name: "no browser flow", key: "browser-flow.json", val: "-",
			want: "the realm profile open-banking holds no key browser-flow.json"},
		{name: "not JSON", key: "client-profiles.json", val: `{"profiles": [`,
			want: "the realm profile open-banking: client-profiles.json: unexpected EOF"},
		{name: "a misspelt field", key: "client-policies.json", val: `{"policies": [{"name": "p", "enabeld": true}]}`,
			want: `the realm profile open-banking: client-policies.json: json: unknown field "enabeld"`},
		{name: "two JSON values", key: "client-profiles.json", val: `{"profiles": []} {}`,
			want: "the realm profile open-banking: client-profiles.json holds more than one JSON value"},
		{name: "no list profiles", key: "client-profiles.json", val: `{}`,
			want: "the realm profile open-banking: client-profiles.json holds no list profiles"},
		{name: "profiles null", key: "client-profiles.json", val: `{"profiles": null}`,
			want: "the realm profile open-banking: client-profiles.json holds no list profiles"},
		{name: "no list policies", key: "client-policies.json", val: `{}`,
			want: "the realm profile open-banking: client-policies.json holds no list policies"},
		{name: "a flow with no alias", key: "browser-flow.json",
			val:  `{"steps": [{"authenticator": "a", "requirement": "REQUIRED"}]}`,
			want: flowPrefix + "the flow has no alias"},
		{name: "the built-in browser flow", key: "browser-flow.json",
			val:  `{"alias": "browser", "steps": [{"authenticator": "a", "requirement": "REQUIRED"}]}`,
			want: flowPrefix + `the flow alias "browser" is Keycloak's built-in browser flow`},
		{name: "a flow with no steps", key: "browser-flow.json", val: `{"alias": "x", "steps": []}`,
			want: flowPrefix + `the flow "x" has no steps`},
		{name: "a step naming both", key: "browser-flow.json",
			val:  `{"alias": "x", "steps": [{"flow": "y", "authenticator": "a", "requirement": "REQUIRED"}]}`,
			want: flowPrefix + `step 1 of "x" names both: a step names exactly one of flow and authenticator`},
		{name: "a step naming neither", key: "browser-flow.json",
			val:  `{"alias": "x", "steps": [{"authenticator": "a", "requirement": "REQUIRED"}, {"requirement": "REQUIRED"}]}`,
			want: flowPrefix + `step 2 of "x" names neither: a step names exactly one of flow and authenticator`},
		{name: "a requirement in lower case", key: "browser-flow.json",
			val:  `{"alias": "x", "steps": [{"authenticator": "a", "requirement": "required"}]}`,
			want: flowPrefix + `step 1 of "x" has the requirement "required", not one of REQUIRED, ALTERNATIVE, DISABLED, CONDITIONAL`},
		{name: "no requirement", key: "browser-flow.json",
			val:  `{"alias": "x", "steps": [{"authenticator": "a"}]}`,
			want: flowPrefix + `step 1 of "x" has the requirement "", not one of REQUIRED, ALTERNATIVE, DISABLED, CONDITIONAL`},
		{name: "an authenticator with steps", key: "browser-flow.json",
			val:  `{"alias": "x", "steps": [{"authenticator": "a", "requirement": "REQUIRED", "steps": [{"authenticator": "b", "requirement": "REQUIRED"}]}]}`,
			want: flowPrefix + `step 1 of "x" is the authenticator "a" and has steps: only a flow has steps`},
		{name: "a fault inside a sub-flow", key: "browser-flow.json",
			val:  `{"alias": "x", "steps": [{"authenticator": "a", "requirement": "REQUIRED"}, {"flow": "y", "requirement": "REQUIRED", "steps": [{"authenticator": "b", "requirement": "MAYBE"}]}]}`,
			want: flowPrefix + `step 1 of "y" has the requirement "MAYBE", not one of REQUIRED, ALTERNATIVE, DISABLED, CONDITIONAL`},
		{name: "two sub-flows of one alias", key: "browser-flow.json",
			val:  `{"alias": "x", "steps": [{"flow": "y", "requirement": "REQUIRED"}, {"flow": "y", "requirement": "REQUIRED"}]}`,
			want: flowPrefix + `step 2 of "x" is the flow "y", an alias already used`},
		{name: "a sub-flow of the flow's own alias", key: "browser-flow.json",
			val:  `{"alias": "x", "steps": [{"flow": "x", "requirement": "REQUIRED"}]}`,
			want: flowPrefix + `step 1 of "x" is the flow "x", an alias already used`},
		{name: "a sub-flow named browser", key: "browser-flow.json",
			val:  `{"alias": "x", "steps": [{"flow": "browser", "requirement": "REQUIRED"}]}`,
			want: flowPrefix + `step 1 of "x" is the flow "browser", an alias already used`},
		{name: "an alias used at two depths", key: "browser-flow.json",
			val:  `{"alias": "x", "steps": [{"flow": "y", "requirement": "REQUIRED", "steps": [{"flow": "z", "requirement": "REQUIRED"}]}, {"flow": "z", "requirement": "REQUIRED"}]}`,
			want: flowPrefix + `step 2 of "x" is the flow "z", an alias already used`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data := chartRealmProfileData(t)
			switch {
			case tc.val == "-":
				delete(data, tc.key)
			case tc.key != "":
				data[tc.key] = tc.val
			}
			p, err := parseRealmProfile("open-banking", data)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("parse: %v", err)
				}
				if p.Name != "open-banking" || p.ClientProfiles == nil || p.ClientPolicies == nil || p.BrowserFlow.Alias == "" {
					t.Errorf("parse returned an incomplete profile: %+v", p)
				}
				return
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("parse: got the error %v, want %q", err, tc.want)
			}
			if !reflect.DeepEqual(p, RealmProfile{}) {
				t.Errorf("a refused profile came back with content: %+v", p)
			}
		})
	}
}

func TestLoadRealmProfile(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		profile string
		objs    func(t *testing.T) []client.Object
		want    string // the error; "" loads
	}{
		{name: "the chart's ConfigMap", profile: "open-banking",
			objs: func(t *testing.T) []client.Object { return []client.Object{chartRealmProfileConfigMap(t)} }},
		{name: "a name that is not a DNS label", profile: "Open_Banking",
			objs: func(t *testing.T) []client.Object { return []client.Object{chartRealmProfileConfigMap(t)} },
			want: `the realm profile name "Open_Banking" is not a DNS label: `},
		{name: "a name with a slash", profile: "open-banking/x",
			objs: func(t *testing.T) []client.Object { return nil },
			want: `the realm profile name "open-banking/x" is not a DNS label: `},
		{name: "no ConfigMap", profile: "open-banking",
			objs: func(t *testing.T) []client.Object { return nil },
			want: `read the ConfigMap keycloak/realm-profile-open-banking: configmaps "realm-profile-open-banking" not found`},
		{name: "the ConfigMap in another namespace", profile: "open-banking",
			objs: func(t *testing.T) []client.Object {
				cm := chartRealmProfileConfigMap(t)
				cm.Namespace = "catalyst-system"
				return []client.Object{cm}
			},
			want: `read the ConfigMap keycloak/realm-profile-open-banking: configmaps "realm-profile-open-banking" not found`},
		{name: "a malformed profile", profile: "open-banking",
			objs: func(t *testing.T) []client.Object {
				cm := chartRealmProfileConfigMap(t)
				delete(cm.Data, "browser-flow.json")
				return []client.Object{cm}
			},
			want: "the realm profile open-banking holds no key browser-flow.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, _, _ := makeReconciler(t, tc.objs(t)...)
			p, err := r.loadRealmProfile(context.Background(), tc.profile)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("load: %v", err)
				}
				if !reflect.DeepEqual(p, testRealmProfile(t)) {
					t.Errorf("load returned %+v, want the chart's profile", p)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("load: got the error %v, want one starting %q", err, tc.want)
			}
		})
	}
}

// The uncached reader is the one the controller may read the ConfigMap with:
// the step reads through it when it is set, not through the cached client.
func TestLoadRealmProfile_ReadsThroughThePodReader(t *testing.T) {
	t.Parallel()
	r, _, _ := makeReconciler(t)
	r.PodReader = fake.NewClientBuilder().WithScheme(r.Scheme()).WithObjects(chartRealmProfileConfigMap(t)).Build()
	p, err := r.loadRealmProfile(context.Background(), "open-banking")
	if err != nil {
		t.Fatalf("load through the PodReader: %v", err)
	}
	if p.BrowserFlow.Alias != "fapi browser" {
		t.Errorf("load through the PodReader returned %+v", p)
	}

	// The ConfigMap only in the cached client is not read when a PodReader
	// is set.
	r2, _, _ := makeReconciler(t, chartRealmProfileConfigMap(t))
	r2.PodReader = fake.NewClientBuilder().WithScheme(r2.Scheme()).Build()
	if _, err := r2.loadRealmProfile(context.Background(), "open-banking"); err == nil {
		t.Errorf("load read the cached client although a PodReader is set")
	}
}

// askingOrg is the sample Organization with its registration's request for
// the realm profile named profile.
func askingOrg(profile string) *orgapi.Organization {
	org := sampleOrg()
	org.Annotations = map[string]string{RealmProfileAnnotation: profile}
	return org
}

// fingateRelease is a HelmRelease of bp-fingate as the application controller
// renders it; installed names the release Helm made of it, "" for none yet.
func fingateRelease(namespace, name, installed string) *unstructured.Unstructured {
	hr := watchObject(helmReleaseGVK)
	hr.SetNamespace(namespace)
	hr.SetName(name)
	hr.Object["spec"] = map[string]any{"chart": map[string]any{"spec": map[string]any{"chart": "bp-fingate"}}}
	if installed != "" {
		hr.Object["status"] = map[string]any{"history": []any{map[string]any{"name": installed, "namespace": namespace, "version": int64(1)}}}
	}
	return hr
}

// bankingOrg asks for the open-banking profile and names its identity scheme.
func bankingOrg() *orgapi.Organization {
	org := askingOrg("open-banking")
	org.Annotations[IdentitySchemeAnnotation] = "bank"
	return org
}

func reconcileOnce(t *testing.T, r *Reconciler) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return res
}

func getAcme(t *testing.T, r *Reconciler) orgapi.Organization {
	t.Helper()
	var got orgapi.Organization
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	return got
}

func conditionTypes(conds []orgapi.Condition) []string {
	out := make([]string, 0, len(conds))
	for _, c := range conds {
		out = append(out, c.Type)
	}
	return out
}

// An Organization that does not ask for a realm profile: its realm is not
// touched and it carries no RealmProfileApplied condition, even with the
// chart's ConfigMap present and Keycloak refusing every profile.
func TestReconcile_RealmProfile_NotAsked(t *testing.T) {
	t.Parallel()
	r, _, kc := makeReconciler(t, sampleOrg(), chartRealmProfileConfigMap(t))
	r.PerOrgRealmEnabled = true
	kc.profileApplyErr = errors.New("HTTP 403")

	reconcileTwice(t, r, "acme")
	reconcileOnce(t, r)

	got := getAcme(t, r)
	wantTypes := []string{"Ready", "IdentityProviderConfigured", "IdentityProviderClaimMappersConfigured", "IacRepoBootstrapped",
		"PerOrgRealmProvisioned", "DNSReady", "IdentityReady", "TLSReady", "PlanKnown", OwnerGrantsReadyCondition}
	if types := conditionTypes(got.Status.Conditions); !reflect.DeepEqual(types, wantTypes) {
		t.Fatalf("conditions %v, want %v", types, wantTypes)
	}
	if got.Status.Conditions[0].Reason == "RealmProfileFailed" {
		t.Errorf("Ready failed on a realm profile nobody asked for: %+v", got.Status.Conditions[0])
	}
	if kc.profileApplyCalls != 0 {
		t.Errorf("ApplyRealmProfile called %d times for an Organization that asks for no profile", kc.profileApplyCalls)
	}
}

// An Organization that asks for the open-banking profile: the controller
// applies the chart's profile to the Organization's realm on every
// reconcile, and reports it.
func TestReconcile_RealmProfile_Applied(t *testing.T) {
	t.Parallel()
	r, _, kc := makeReconciler(t, bankingOrg(), chartRealmProfileConfigMap(t),
		fingateRelease("acme", "banking-rtz-a", "banking-rtz-a"), fingateRelease("other", "banking-rtz-a", "banking-rtz-a"))
	r.PerOrgRealmEnabled = true

	reconcileTwice(t, r, "acme")

	got := getAcme(t, r)
	if n := len(got.Status.Conditions); n != 11 {
		t.Fatalf("expected 11 conditions (the 10 of every Organization + RealmProfileApplied), got %d: %v",
			n, conditionTypes(got.Status.Conditions))
	}
	c := got.Status.Conditions[10]
	if c.Type != "RealmProfileApplied" || c.Status != "True" || c.Reason != "ProfileApplied" ||
		c.Message != "the realm acme holds the realm profile open-banking" {
		t.Errorf("condition 8: got %+v, want RealmProfileApplied=True/ProfileApplied for the realm acme", c)
	}
	if got.Status.Conditions[0].Reason == "RealmProfileFailed" {
		t.Errorf("Ready: %+v", got.Status.Conditions[0])
	}
	// The chart's profile, its consent step configured for this Organization.
	want := testRealmProfile(t)
	want.BrowserFlow.Steps[1].Config = map[string]string{"authz-url": "https://banking-rtz-a.acme.svc:8081", "identity-scheme": "bank"}
	if !reflect.DeepEqual(kc.profiles["acme"], want) {
		t.Errorf("the realm acme was given %+v, want %+v", kc.profiles["acme"], want)
	}
	if len(kc.profiles) != 1 {
		t.Errorf("profiles were applied to the realms %v, want only acme", kc.profiles)
	}
	calls := kc.profileApplyCalls
	if calls == 0 {
		t.Fatalf("ApplyRealmProfile was not called")
	}
	reconcileOnce(t, r)
	if kc.profileApplyCalls != calls+1 {
		t.Errorf("a reconcile applied the profile %d times, want once: the profile is applied on every reconcile",
			kc.profileApplyCalls-calls)
	}
}

// While the address or the scheme of the consent step is not known, the rest
// of the profile is applied and the condition says what is missing: the
// profile is not reported as applied.
func TestReconcile_RealmProfile_ConsentStepNotConfigured(t *testing.T) {
	t.Parallel()
	const prefix = "the realm acme holds the realm profile open-banking, but its consent step is not configured: "
	for name, c := range map[string]struct {
		org  *orgapi.Organization
		objs []client.Object
		want string
	}{
		"no identity scheme": {askingOrg("open-banking"), []client.Object{fingateRelease("acme", "banking", "banking")},
			"the Organization has no annotation orgs.openova.io/identity-scheme"},
		"no release": {bankingOrg(), nil, "no release of bp-fingate is installed in acme"},
		"a release not installed yet": {bankingOrg(), []client.Object{fingateRelease("acme", "banking", "")},
			"no release of bp-fingate is installed in acme"},
		"two releases": {bankingOrg(), []client.Object{fingateRelease("acme", "banking", "banking"), fingateRelease("acme", "second", "second")},
			"acme holds 2 releases of bp-fingate, one is expected"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _, kc := makeReconciler(t, append(c.objs, c.org, chartRealmProfileConfigMap(t))...)
			r.PerOrgRealmEnabled = true
			reconcileTwice(t, r, "acme")
			got := getAcme(t, r)
			cond := got.Status.Conditions[len(got.Status.Conditions)-1]
			if cond.Type != "RealmProfileApplied" || cond.Status != "False" || cond.Reason != "ConsentStepNotConfigured" || cond.Message != prefix+c.want {
				t.Errorf("condition %+v, want RealmProfileApplied=False/ConsentStepNotConfigured %q", cond, prefix+c.want)
			}
			if !reflect.DeepEqual(kc.profiles["acme"], testRealmProfile(t)) {
				t.Errorf("the realm was given %+v, want the chart's profile without a configuration", kc.profiles["acme"])
			}
		})
	}
}

// With per-Organization realms disabled there is no realm to give the
// profile: the step says so and the reconcile goes on.
func TestReconcile_RealmProfile_RealmsDisabled(t *testing.T) {
	t.Parallel()
	r, _, kc := makeReconciler(t, askingOrg("open-banking"), chartRealmProfileConfigMap(t))

	reconcileOnce(t, r)

	got := getAcme(t, r)
	if n := len(got.Status.Conditions); n != 11 {
		t.Fatalf("expected 11 conditions, got %d: %v", n, conditionTypes(got.Status.Conditions))
	}
	c := got.Status.Conditions[10]
	if c.Type != "RealmProfileApplied" || c.Status != "False" || c.Reason != "RealmDisabled" ||
		c.Message != "the Organization asks for a realm profile, but per-Organization realms are disabled in this controller" {
		t.Errorf("condition 8: got %+v, want RealmProfileApplied=False/RealmDisabled", c)
	}
	if got.Status.Conditions[0].Reason == "RealmProfileFailed" {
		t.Errorf("Ready: %+v", got.Status.Conditions[0])
	}
	if kc.profileApplyCalls != 0 {
		t.Errorf("ApplyRealmProfile called %d times with per-Organization realms disabled", kc.profileApplyCalls)
	}
}

// A profile that cannot be read, or that Keycloak refuses, fails the
// reconcile: Ready says which, and the reconcile is retried.
func TestReconcile_RealmProfile_Failures(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		profile   string
		objs      func(t *testing.T) []client.Object
		kcErr     error
		wantMsg   string
		wantCalls int
	}{
		{name: "no ConfigMap", profile: "open-banking",
			objs:    func(t *testing.T) []client.Object { return nil },
			wantMsg: "the realm profile the Organization asks for cannot be read: see the controller log"},
		{name: "a name that is not a DNS label", profile: "Open_Banking",
			objs:    func(t *testing.T) []client.Object { return []client.Object{chartRealmProfileConfigMap(t)} },
			wantMsg: "the realm profile the Organization asks for cannot be read: see the controller log"},
		{name: "a malformed profile", profile: "open-banking",
			objs: func(t *testing.T) []client.Object {
				cm := chartRealmProfileConfigMap(t)
				cm.Data["browser-flow.json"] = `{"alias": "browser", "steps": [{"authenticator": "a", "requirement": "REQUIRED"}]}`
				return []client.Object{cm}
			},
			wantMsg: "the realm profile the Organization asks for cannot be read: see the controller log"},
		{name: "Keycloak refuses", profile: "open-banking",
			objs:      func(t *testing.T) []client.Object { return []client.Object{chartRealmProfileConfigMap(t)} },
			kcErr:     errors.New("keycloak: PUT acme/client-policies/policies: HTTP 400: unknown profile"),
			wantMsg:   "Keycloak refused the realm profile: see the controller log",
			wantCalls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, _, kc := makeReconciler(t, append(tc.objs(t), askingOrg(tc.profile))...)
			r.PerOrgRealmEnabled = true
			kc.profileApplyErr = tc.kcErr

			reconcileOnce(t, r) // adds the per-Organization realm finalizer
			res := reconcileOnce(t, r)

			if res.RequeueAfter != 30*time.Second {
				t.Errorf("a failed realm profile requeues after %v, want 30s", res.RequeueAfter)
			}
			got := getAcme(t, r)
			wantTypes := []string{"Ready", "DNSReady", "IdentityReady", "TLSReady"}
			if types := conditionTypes(got.Status.Conditions); !reflect.DeepEqual(types, wantTypes) {
				t.Fatalf("conditions %v, want %v", types, wantTypes)
			}
			c := got.Status.Conditions[0]
			if c.Status != "False" || c.Reason != "RealmProfileFailed" || c.Message != tc.wantMsg {
				t.Errorf("Ready: got %+v, want False/RealmProfileFailed %q", c, tc.wantMsg)
			}
			if kc.profileApplyCalls != tc.wantCalls {
				t.Errorf("ApplyRealmProfile called %d times, want %d", kc.profileApplyCalls, tc.wantCalls)
			}
		})
	}
}
