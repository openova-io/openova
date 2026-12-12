// plan_quota_platform_scope_7067_test.go — the per-Organization namespace is
// admitted in TWO scopes (Refs #7067, platform_scope.go): platform-quota for
// the pods OpenOva delivers (PriorityClass catalyst-org-platform, stamped by
// the Kyverno NamespacedMutatingPolicy org-platform-scope), plan-quota for
// every other pod.
//
// Five properties:
//
//  1. OBJECTS — the PriorityClass, the Policy and both quotas render together,
//     are listed in the boundary kustomization, and carry the shape that makes
//     them safe on a live cluster (never-pruned class, never-preempting class,
//     force-recreate on the immutable scopeSelector, autogen off).
//  2. SELECTORS — the Policy's match clauses are exactly platformScope, and the
//     predicate classifies every pod the Organization namespace actually holds:
//     the pods of hw307 acmewalk307 (2026-11-08, read-only kubectl) and the
//     hook pods `helm template` renders from the stack charts with the BSS
//     door's values — including the keycloak-config-cli hook that wedged
//     hw307 — and the label sets of the retired bp-newapi and bp-openclaw,
//     which an Organization created before AIP-181 still runs and which are
//     no longer platform scope.
//  3. TRANSIENTS — every hook figure in platformTransients equals its Source,
//     and the Surge flag matches each workload's controller kind.
//  4. FIGURES — platform-quota pinned by value.
//  5. INSTALL LIST — every HelmRelease the org-controller renders into the
//     namespace is the vCluster (the control plane modelled in
//     vclusterControlPlane); the BSS door's are covered by
//     TestPlatformStack_CoversTheBSSDoorInstallList (stack ∪ purchase).
//
// Reads leave this module; run under -count=1 (scripts/check-go-test-count1.sh).
package gitops

import (
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"text/template"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

// ─── 1. OBJECTS ──────────────────────────────────────────────────────────────

func TestPlatformScope_ObjectsRenderTogetherAndSafely(t *testing.T) {
	t.Parallel()
	for slug := range planQuotaTable {
		out := renderPlan(t, slug)
		for _, f := range []string{"resourcequota.yaml", platformQuotaDoc, priorityClassDoc, platformScopePolicyDoc} {
			if _, ok := out["vcluster/"+f]; !ok {
				t.Fatalf("plan %q: vcluster/%s not rendered — the two scopes render together or not at all", slug, f)
			}
		}
		var k struct {
			Resources []string `json:"resources"`
		}
		if err := yaml.Unmarshal(out["vcluster/kustomization.yaml"], &k); err != nil {
			t.Fatal(err)
		}
		listed := map[string]bool{}
		for _, r := range k.Resources {
			listed[r] = true
		}
		for _, f := range []string{"resourcequota.yaml", platformQuotaDoc, priorityClassDoc, platformScopePolicyDoc} {
			if !listed[f] {
				t.Errorf("plan %q: boundary kustomization does not list %s — Flux would never apply it", slug, f)
			}
		}
	}

	out := renderPlan(t, "m")
	var pc struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name        string            `json:"name"`
			Namespace   string            `json:"namespace"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Value            int64  `json:"value"`
		GlobalDefault    bool   `json:"globalDefault"`
		PreemptionPolicy string `json:"preemptionPolicy"`
	}
	if err := yaml.Unmarshal(out["vcluster/"+priorityClassDoc], &pc); err != nil {
		t.Fatal(err)
	}
	if pc.Kind != "PriorityClass" || pc.Metadata.Name != OrgPlatformPriorityClassName || pc.Metadata.Namespace != "" {
		t.Errorf("PriorityClass = %s %q ns=%q, want cluster-scoped PriorityClass %q", pc.Kind, pc.Metadata.Name, pc.Metadata.Namespace, OrgPlatformPriorityClassName)
	}
	if pc.Metadata.Annotations["kustomize.toolkit.fluxcd.io/prune"] != "disabled" {
		t.Errorf("PriorityClass must never be pruned — every Organization renders it, and tearing one down must not remove it from the others")
	}
	if pc.GlobalDefault || pc.PreemptionPolicy != "Never" || pc.Value != orgPlatformPriorityValue {
		t.Errorf("PriorityClass globalDefault=%v preemptionPolicy=%q value=%d, want false / Never / %d", pc.GlobalDefault, pc.PreemptionPolicy, pc.Value, orgPlatformPriorityValue)
	}
	if pc.Value >= 100000000 || pc.Value <= 0 {
		t.Errorf("PriorityClass value %d must sit above default-0 pods and below catalyst-control-plane (100000000)", pc.Value)
	}
	// Same bytes for every Organization: it is ONE cluster object applied by
	// N Kustomizations; a per-Org difference would make them fight.
	other, err := Render(Inputs{Slug: "other", DisplayName: "Other", Tier: "org", PlanSlug: "xl",
		SovereignFQDN: "y.example", HostCluster: "hz2", VClusterChartVersion: "0.33.*", OverageMode: OverageModeGrow})
	if err != nil {
		t.Fatal(err)
	}
	if string(other["vcluster/"+priorityClassDoc]) != string(out["vcluster/"+priorityClassDoc]) {
		t.Errorf("PriorityClass renders differently for two Organizations — N Kustomizations would fight over one cluster object")
	}

	pols := parsePolicies(t, out["vcluster/"+platformScopePolicyDoc])
	if len(pols) != 2 {
		t.Fatalf("%s holds %d policies, want the stamp and the synced-pod refusal", platformScopePolicyDoc, len(pols))
	}
	stamp, deny := pols[0], pols[1]
	for _, c := range []struct {
		p          kyvernoPolicy
		kind, name string
	}{{stamp, "NamespacedMutatingPolicy", PlatformScopePolicyName}, {deny, "NamespacedValidatingPolicy", PlatformScopePolicyName + "-synced-pods"}} {
		p := c.p
		if p.APIVersion != "policies.kyverno.io/v1" || p.Kind != c.kind || p.Metadata.Namespace != "acme" || p.Metadata.Name != c.name {
			t.Errorf("policy = %s %s %s/%s, want policies.kyverno.io/v1 %s acme/%s", p.APIVersion, p.Kind, p.Metadata.Namespace, p.Metadata.Name, c.kind, c.name)
		}
		// Autogen off: a rule generated onto a Job's pod template would patch an
		// immutable field. An empty list turns it off; an absent one does not.
		if p.Spec.Autogen == nil || p.Spec.Autogen.PodControllers == nil || p.Spec.Autogen.PodControllers.Controllers == nil || len(p.Spec.Autogen.PodControllers.Controllers) != 0 {
			t.Errorf("%s: autogen must be off with an empty controller list, got %+v", c.kind, p.Spec.Autogen)
		}
		if p.Spec.Evaluation.Background.Enabled == nil || *p.Spec.Evaluation.Background.Enabled {
			t.Errorf("%s: background must be disabled for an admission policy", c.kind)
		}
		rr := p.Spec.MatchConstraints.ResourceRules
		if len(rr) != 1 || strings.Join(rr[0].APIGroups, ",") != "" || strings.Join(rr[0].APIVersions, ",") != "v1" ||
			strings.Join(rr[0].Resources, ",") != "pods" || strings.Join(rr[0].Operations, ",") != "CREATE" {
			t.Errorf("%s: resource rules %+v, want Pod CREATE only", c.kind, rr)
		}
	}
	// The Priority admission plugin stamps spec.priority / preemptionPolicy
	// BEFORE the webhook and is re-invoked after it; a name-only patch is
	// refused ("the integer value of priority (0) must not be provided",
	// proven on the hw307-A apiserver). The patch must set the name and
	// REMOVE both computed fields, exactly these three ops in this order;
	// each remove only when its field is there.
	if len(stamp.Spec.Mutations) != 1 || stamp.Spec.Mutations[0].PatchType != "JSONPatch" {
		t.Fatalf("stamp mutations = %+v, want one JSONPatch", stamp.Spec.Mutations)
	}
	expr := stamp.Spec.Mutations[0].JSONPatch.Expression
	got := []string{}
	for _, m := range regexp.MustCompile(`JSONPatch\{op: '(\w+)', path: '([^']+)'(?:, value: '([^']*)')?\}`).FindAllStringSubmatch(expr, -1) {
		got = append(got, m[1]+" "+m[2]+" "+m[3])
	}
	want := []string{"add /spec/priorityClassName " + OrgPlatformPriorityClassName, "remove /spec/priority ", "remove /spec/preemptionPolicy "}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("mutation ops = %v, want %v (from %q)", got, want, expr)
	}
	for _, f := range []string{"priority", "preemptionPolicy"} {
		if !strings.Contains(expr, "(has(object.spec."+f+") ? [JSONPatch{op: 'remove', path: '/spec/"+f+"'}] : [])") {
			t.Errorf("the remove of /spec/%s must be made only when the field is there: %q", f, expr)
		}
	}
	if len(deny.Spec.ValidationActions) != 1 || deny.Spec.ValidationActions[0] != "Deny" {
		t.Errorf("synced-pod refusal validationActions = %v, want [Deny]", deny.Spec.ValidationActions)
	}
	if len(deny.Spec.MatchConditions) != 1 || deny.Spec.MatchConditions[0].Expression != "'vcluster.loft.sh/managed-by' in object.metadata.?labels.orValue({})" {
		t.Errorf("synced-pod refusal must match the synced pods only: %+v", deny.Spec.MatchConditions)
	}
	if len(deny.Spec.Validations) != 1 || deny.Spec.Validations[0].Expression != "object.spec.?priorityClassName.orValue('') != '"+OrgPlatformPriorityClassName+"'" {
		t.Errorf("synced-pod refusal validations = %+v, want a refusal of %s", deny.Spec.Validations, OrgPlatformPriorityClassName)
	}
}

// kyvernoPolicy is a NamespacedMutatingPolicy or NamespacedValidatingPolicy
// of the platform scope, the fields these tests read.
type kyvernoPolicy struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		ValidationActions []string `json:"validationActions"`
		Autogen           *struct {
			PodControllers *struct {
				Controllers []string `json:"controllers"`
			} `json:"podControllers"`
		} `json:"autogen"`
		Evaluation struct {
			Background struct {
				Enabled *bool `json:"enabled"`
			} `json:"background"`
		} `json:"evaluation"`
		MatchConstraints struct {
			ResourceRules []struct {
				APIGroups   []string `json:"apiGroups"`
				APIVersions []string `json:"apiVersions"`
				Operations  []string `json:"operations"`
				Resources   []string `json:"resources"`
			} `json:"resourceRules"`
		} `json:"matchConstraints"`
		MatchConditions []struct {
			Name       string `json:"name"`
			Expression string `json:"expression"`
		} `json:"matchConditions"`
		Mutations []struct {
			PatchType string `json:"patchType"`
			JSONPatch struct {
				Expression string `json:"expression"`
			} `json:"jsonPatch"`
		} `json:"mutations"`
		Validations []struct {
			Expression string `json:"expression"`
		} `json:"validations"`
	} `json:"spec"`
}

func parsePolicies(t *testing.T, b []byte) []kyvernoPolicy {
	t.Helper()
	var out []kyvernoPolicy
	for _, doc := range strings.Split(string(b), "\n---\n") {
		var p kyvernoPolicy
		if err := yaml.Unmarshal([]byte(doc), &p); err != nil {
			t.Fatalf("platform-scope policy did not parse: %v\n%s", err, doc)
		}
		out = append(out, p)
	}
	return out
}

// TestPlatformScope_RenderWritesNoLegacyPolicyKind: no file the renderer
// writes for an Organization, on any plan, holds a policy of the legacy kinds
// ClusterPolicy or Policy of group kyverno.io (gate check CMP-G06 refuses
// them; engine 1.20 stops running them), and the platform-scope file holds
// exactly the two current kinds. An Organization rendered before has its
// legacy Policy pruned by Flux: the file keeps its path in the boundary
// kustomization (TestPlatformScope_ObjectsRenderTogetherAndSafely) and the
// boundary Kustomization prunes (per_org_flux_test.go,
// TestReconcile_RewritesTheLegacyPlatformScopePolicy).
func TestPlatformScope_RenderWritesNoLegacyPolicyKind(t *testing.T) {
	t.Parallel()
	docs := 0
	for slug := range planQuotaTable {
		out := renderPlan(t, slug)
		for path, b := range out {
			for _, doc := range strings.Split(string(b), "\n---") {
				var o struct {
					APIVersion string `json:"apiVersion"`
					Kind       string `json:"kind"`
				}
				if yaml.Unmarshal([]byte(doc), &o) != nil || o.Kind == "" {
					continue
				}
				docs++
				if strings.HasPrefix(o.APIVersion, "kyverno.io/") && (o.Kind == "Policy" || o.Kind == "ClusterPolicy") {
					t.Errorf("plan %q: %s holds the legacy policy kind %s %s", slug, path, o.APIVersion, o.Kind)
				}
			}
		}
		kinds := []string{}
		for _, p := range parsePolicies(t, out["vcluster/"+platformScopePolicyDoc]) {
			kinds = append(kinds, p.APIVersion+" "+p.Kind+" "+p.Metadata.Name)
		}
		if want := "policies.kyverno.io/v1 NamespacedMutatingPolicy org-platform-scope|policies.kyverno.io/v1 NamespacedValidatingPolicy org-platform-scope-synced-pods"; strings.Join(kinds, "|") != want {
			t.Errorf("plan %q: %s holds %v, want %s", slug, platformScopePolicyDoc, kinds, want)
		}
	}
	if docs < 10 {
		t.Fatalf("vacuity: read only %d documents", docs)
	}
}

// ─── 2. SELECTORS ────────────────────────────────────────────────────────────

func TestPlatformScope_PolicyMatchesTable(t *testing.T) {
	t.Parallel()
	stamp := parsePolicies(t, renderPlan(t, "s")["vcluster/"+platformScopePolicyDoc])[0]
	cond := map[string]string{}
	for _, c := range stamp.Spec.MatchConditions {
		cond[c.Name] = c.Expression
	}
	if len(cond) != 3 {
		t.Errorf("stamp match conditions %v, want the synced exclusion, the customer's-usage exclusion and the selection", cond)
	}
	in := regexp.MustCompile(`variables\.labels\[\?'([^']+)'\]\.orValue\(''\) in \[([^\]]*)\]`)
	got := map[string][]string{}
	for _, m := range in.FindAllStringSubmatch(cond["platform-pod"], -1) {
		for _, v := range strings.Split(m[2], ", ") {
			got[m[1]] = append(got[m[1]], strings.Trim(v, "'"))
		}
	}
	if m := regexp.MustCompile(`variables\.labels\[\?'app'\]\.orValue\(''\) == '([^']*)'`).FindStringSubmatch(cond["platform-pod"]); m != nil {
		got["app"] = []string{m[1]}
	}
	for _, m := range regexp.MustCompile(`variables\.labels\[\?'cnpg\.io/cluster'\]\.orValue\(''\)\.endsWith\('([^']*)'\)`).FindAllStringSubmatch(cond["platform-pod"], -1) {
		got["cnpg.io/cluster"] = append(got["cnpg.io/cluster"], m[1])
	}
	// The stamp recognises the static table AND every retiring release
	// (recognisedScope): a retiring release's pods keep the platform class
	// while they exist, whether the funnel still writes it or not.
	want := map[string][]string{
		"app.kubernetes.io/instance":    recognisedScope.InstanceReleases,
		"app.kubernetes.io/name":        recognisedScope.ChartNames,
		"catalyst.openova.io/blueprint": recognisedScope.Blueprints,
		"cnpg.io/cluster":               recognisedScope.CNPGClusterSuffixes,
		"app":                           {recognisedScope.ControlPlaneApp},
	}
	if len(got) != len(want) || strings.Count(cond["platform-pod"], "||") != len(want)-2+len(recognisedScope.CNPGClusterSuffixes) {
		t.Errorf("selection keys %v, want %v, joined by ||: %q", keys(got), keys(want), cond["platform-pod"])
	}
	for k, w := range want {
		if strings.Join(sorted(got[k]), ",") != strings.Join(sorted(w), ",") {
			t.Errorf("selection %s = %v, recognisedScope says %v", k, got[k], w)
		}
	}
	for _, r := range retiring {
		for _, b := range r.Scope.Blueprints {
			if !strings.Contains(cond["platform-pod"], "'"+b+"'") {
				t.Errorf("stamp selection drops retiring %s's blueprint %s: %q", r.Release, b, cond["platform-pod"])
			}
		}
	}
	if cond["not-synced-out-of-the-vcluster"] != "!('vcluster.loft.sh/managed-by' in variables.labels)" {
		t.Errorf("stamp does not exclude synced pods (vcluster.loft.sh/managed-by): %q", cond["not-synced-out-of-the-vcluster"])
	}
	if want := "!(variables.labels[?'app.kubernetes.io/component'].orValue('') in ['" + strings.Join(recognisedScope.ExcludeComponents, "', '") + "'])"; len(recognisedScope.ExcludeComponents) == 0 || cond["not-the-customers-usage"] != want {
		t.Errorf("stamp customer's-usage exclusion %q, want %q", cond["not-the-customers-usage"], want)
	}
}

// TestPlatformScope_EmptyListsRenderNoCondition: celList of an empty list
// renders ” — `in [”]` would match every pod without the label. The static
// table alone has no exclusion and no CNPG suffix, so a render over it must
// carry neither condition, never an empty list.
func TestPlatformScope_EmptyListsRenderNoCondition(t *testing.T) {
	t.Parallel()
	if len(platformScope.ExcludeComponents) != 0 || len(platformScope.CNPGClusterSuffixes) != 0 {
		t.Fatalf("vacuity: the static table now carries %v / %v", platformScope.ExcludeComponents, platformScope.CNPGClusterSuffixes)
	}
	tpl := template.Must(template.New("p").Funcs(funcs()).Parse(platformScopePolicyTemplate))
	var b strings.Builder
	if err := tpl.Execute(&b, map[string]any{"Slug": "acme", "Scope": platformScope, "PlatformScopePolicy": PlatformScopePolicyName, "PlatformPriorityClass": OrgPlatformPriorityClassName}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"not-the-customers-usage", "endsWith", "in ['']", "in []"} {
		if strings.Contains(b.String(), bad) {
			t.Errorf("a render over the static table carries %q", bad)
		}
	}
	if !strings.Contains(b.String(), "'bp-keycloak'") {
		t.Fatalf("vacuity: the render does not carry the static table: %s", b.String())
	}
}

// platformScopeFixture is one pod's labels and the scope it must land in.
type platformScopeFixture struct {
	name     string
	labels   map[string]string
	platform bool
}

// hw307Pods are the label sets of the pods in acmewalk307 on hw307 region A,
// 2026-11-08 (kubectl get pods -o json, read-only), with the scope each one
// belongs in. bp-newapi and bp-openclaw are retiring (platform_scope.go,
// retiring): the funnel no longer writes them, but while an existing
// Organization still runs them their pods stay platform.
var hw307Pods = []platformScopeFixture{
	{"vcluster-0", map[string]string{"app": "vcluster", "release": "vcluster"}, true},
	{"bp-keycloak-0", map[string]string{"app.kubernetes.io/instance": "bp-keycloak", "app.kubernetes.io/name": "keycloak", "app.kubernetes.io/component": "keycloak"}, true},
	{"bp-keycloak-postgresql-0", map[string]string{"app.kubernetes.io/instance": "bp-keycloak", "app.kubernetes.io/name": "postgresql", "app.kubernetes.io/component": "primary"}, true},
	{"bp-newapi-newapi-pg-1 (retiring)", map[string]string{"app.kubernetes.io/instance": "bp-newapi-newapi-pg", "app.kubernetes.io/name": "postgresql", "cnpg.io/cluster": "bp-newapi-newapi-pg"}, true},
	{"bp-openclaw-controller (retiring)", map[string]string{"app.kubernetes.io/instance": "bp-openclaw", "app.kubernetes.io/name": "bp-openclaw"}, true},
	{"bp-agenity-0", map[string]string{"app.kubernetes.io/instance": "bp-agenity", "app.kubernetes.io/name": "bp-agenity"}, true},
	{"oidc-gate-agenity-acmewalk307", map[string]string{"app.kubernetes.io/name": "bp-oidc-gate"}, true},
	{"bp-stalwart-tenant-0", map[string]string{"app.kubernetes.io/instance": "bp-stalwart-tenant", "app.kubernetes.io/name": "bp-stalwart-tenant"}, false},
	{"bp-stalwart-tenant-webmail", map[string]string{"app.kubernetes.io/instance": "bp-stalwart-tenant", "app.kubernetes.io/name": "bp-stalwart-tenant", "app.kubernetes.io/component": "webmail"}, false},
	{"bp-stalwart-tenant-setup", map[string]string{"app.kubernetes.io/instance": "bp-stalwart-tenant", "app.kubernetes.io/name": "bp-stalwart-tenant"}, false},
	{"bp-wordpress-tenant", map[string]string{"app.kubernetes.io/instance": "bp-wordpress-tenant", "app.kubernetes.io/name": "bp-wordpress-tenant"}, false},
	{"wordpress-db-1", map[string]string{"app.kubernetes.io/instance": "wordpress-db", "app.kubernetes.io/name": "postgresql", "cnpg.io/cluster": "wordpress-db"}, false},
	{"wordpress-db-replica-1-pgbasebackup", map[string]string{"app.kubernetes.io/instance": "wordpress-db-replica", "app.kubernetes.io/name": "postgresql", "cnpg.io/cluster": "wordpress-db-replica"}, false},
	{"bookstack (synced)", map[string]string{"app": "bookstack", "vcluster.loft.sh/managed-by": "vcluster", "vcluster.loft.sh/namespace": "acmewalk307"}, false},
}

// renderedHookPods are pods `helm template` renders from the stack and
// purchase charts with the BSS door's values (2026-11-08), as their
// controllers create them — the ones no live snapshot shows because they
// exist only during a Helm operation.
var renderedHookPods = []platformScopeFixture{
	// The hook that wedged hw307: bitnami keycloak 25.2.0 keycloak-config-cli-job.yaml.
	{"bp-keycloak-keycloak-config-cli (hook)", map[string]string{"app.kubernetes.io/instance": "bp-keycloak", "app.kubernetes.io/name": "keycloak", "app.kubernetes.io/component": "keycloak-config-cli"}, true},
	// ADR-0015 D5: an Application-rendered HelmRelease is <app>-<cluster>, so
	// the instance label is the Application's; the chart name is fixed.
	{"agenity-hz-a (Application-rendered release)", map[string]string{"app.kubernetes.io/instance": "agenity-hz-a", "app.kubernetes.io/name": "bp-agenity"}, true},
	{"pod stamped catalyst.openova.io/blueprint: bp-agenity", map[string]string{"catalyst.openova.io/blueprint": "bp-agenity"}, true},
	// The retiring bp-newapi and bp-openclaw: every label set their charts
	// render stays platform while they exist, on whichever selector it
	// matches — the instance, the chart name, the blueprint, the CNPG cluster.
	{"bp-newapi-admin-seed (retiring hook)", map[string]string{"app.kubernetes.io/instance": "bp-newapi", "app.kubernetes.io/name": "newapi-admin-seed"}, true},
	{"bp-newapi-db-dsn-sync (retiring hook)", map[string]string{"app.kubernetes.io/name": "newapi-db-dsn-sync"}, true},
	{"bp-newapi-admin-promote (retiring CronJob)", map[string]string{"app.kubernetes.io/instance": "bp-newapi", "app.kubernetes.io/name": "newapi-admin-promote"}, true},
	{"newapi-eswebhook-gate (retiring pre hook)", map[string]string{"catalyst.openova.io/blueprint": "bp-newapi", "catalyst.openova.io/component": "external-secrets-webhook-gate"}, true},
	{"newapi-hz-a deployment (retiring)", map[string]string{"app.kubernetes.io/instance": "newapi-hz-a", "app.kubernetes.io/name": "bp-newapi"}, true},
	{"newapi-hz-a CNPG (retiring)", map[string]string{"cnpg.io/cluster": "newapi-hz-a-newapi-pg"}, true},
	// The per-user pod is the customer's usage, never platform: its
	// component label keeps it out (retiring bp-openclaw ExcludeComponents).
	{"openclaw per-user workspace pod", map[string]string{"app.kubernetes.io/name": "bp-openclaw", "app.kubernetes.io/component": "per-user-pod", "catalyst.openova.io/blueprint": "bp-openclaw"}, false},
	// The purchase's hooks.
	{"bp-wordpress-tenant-admin-user (hook)", map[string]string{"app.kubernetes.io/name": "wordpress-admin-user"}, false},
	{"bp-wordpress-tenant-oidc-config (hook)", map[string]string{"app.kubernetes.io/name": "wordpress-oidc-config"}, false},
	// A customer forging platform labels inside its vCluster stays customer.
	{"synced pod forging bp-keycloak labels", map[string]string{"app.kubernetes.io/instance": "bp-keycloak", "vcluster.loft.sh/managed-by": "vcluster"}, false},
	{"synced vcluster coredns", map[string]string{"k8s-app": "kube-dns", "vcluster.loft.sh/managed-by": "vcluster", "vcluster.loft.sh/namespace": "kube-system"}, false},
}

func TestPlatformScope_ClassifiesEveryPod(t *testing.T) {
	t.Parallel()
	nPlat, nCust := 0, 0
	for _, f := range append(append([]platformScopeFixture(nil), hw307Pods...), renderedHookPods...) {
		if got := InPlatformScope(f.labels); got != f.platform {
			t.Errorf("%s: InPlatformScope = %v, want %v (labels %v)", f.name, got, f.platform, f.labels)
		}
		if f.platform {
			nPlat++
		} else {
			nCust++
		}
	}
	if nPlat < 8 || nCust < 10 {
		t.Fatalf("vacuity: %d platform / %d customer fixtures", nPlat, nCust)
	}
}

// TestPlatformScope_ChartLabelsAreInTheTable reads the app.kubernetes.io/name
// literals the OpenOva stack charts stamp on their pod templates, so a new
// hook Job with a new name label cannot land outside the platform scope.
func TestPlatformScope_ChartLabelsAreInTheTable(t *testing.T) {
	t.Parallel()
	// The recognised scope: the written stack plus every retiring release,
	// whose pods stay platform while an existing Organization runs them.
	names := map[string]bool{}
	for _, n := range recognisedScope.ChartNames {
		names[n] = true
	}
	lit := regexp.MustCompile(`(?m)^\s+app\.kubernetes\.io/name:\s*([a-z0-9-]+)\s*$`)
	seen := 0
	for _, f := range [][]string{
		{"platform", "newapi", "chart", "templates", "admin-sso-seed-job.yaml"},
		{"platform", "newapi", "chart", "templates", "database-secret-sync-job.yaml"},
		{"platform", "newapi", "chart", "templates", "channel-seed-job.yaml"},
		{"products", "agenity", "chart", "templates", "oidc-gate.yaml"},
	} {
		ms := lit.FindAllStringSubmatch(readRepo(t, f...), -1)
		if len(ms) == 0 {
			t.Errorf("vacuity: %s holds no app.kubernetes.io/name literal — the scanner missed", strings.Join(f, "/"))
		}
		for _, m := range ms {
			seen++
			if !names[m[1]] {
				t.Errorf("%s stamps app.kubernetes.io/name %s, which recognisedScope.ChartNames does not carry — that pod would be admitted against the customer's plan-quota", strings.Join(f, "/"), m[1])
			}
		}
	}
	if seen < 8 {
		t.Fatalf("vacuity: found only %d name literals — the scanner missed", seen)
	}
	// The chart-derived names come from each chart's name helper = Chart.yaml name.
	for _, c := range [][]string{
		{"platform", "newapi", "chart", "Chart.yaml"},
		{"platform", "openclaw", "chart", "Chart.yaml"},
		{"products", "agenity", "chart", "Chart.yaml"},
	} {
		m := regexp.MustCompile(`(?m)^name:\s*(\S+)`).FindStringSubmatch(readRepo(t, c...))
		if m == nil || !names[m[1]] {
			t.Errorf("%s chart name %v is not in recognisedScope.ChartNames", strings.Join(c, "/"), m)
		}
	}
	// The eswebhook gate hook carries only the blueprint label.
	if !strings.Contains(readRepo(t, "platform", "newapi", "chart", "templates", "000-external-secrets-webhook-readiness-job.yaml"),
		"catalyst.openova.io/blueprint: bp-newapi") {
		t.Errorf("newapi eswebhook gate no longer carries catalyst.openova.io/blueprint: bp-newapi — re-point the retiring bp-newapi Blueprints")
	}
	// The per-user pod's component label is what keeps it in the customer scope.
	if !strings.Contains(readRepo(t, "platform", "openclaw", "chart", "templates", "per-user-pod-template.yaml"),
		"app.kubernetes.io/component: per-user-pod") {
		t.Errorf("openclaw per-user pods no longer carry app.kubernetes.io/component: per-user-pod — they would be stamped platform and escape the customer's quota")
	}
}

// ─── 3. TRANSIENTS ───────────────────────────────────────────────────────────

func TestPlatformTransients_PinnedToSources(t *testing.T) {
	t.Parallel()
	by := map[string]platformTransient{}
	for _, tr := range platformTransients {
		by[tr.Name] = tr
	}
	kc := helmReleaseValues(t, controllerKeycloakDoc(t))
	sameShape(t, "keycloak-config-cli", by["bp-keycloak-keycloak-config-cli"].Containers[0], shapeAt(t, kc, "keycloak", "keycloakConfigCli", "resources"))

	// The retiring bp-newapi's hooks: still pinned to the chart while an
	// existing Organization runs the release.
	_, modelled := modelledPlatform(retiring)
	ret := map[string]platformTransient{}
	for _, tr := range modelled {
		ret[tr.Name] = tr
	}
	seed := readRepo(t, "platform", "newapi", "chart", "templates", "admin-sso-seed-job.yaml")
	def := regexp.MustCompile(`\$seed\.resources \| default \(dict "requests" \(dict "cpu" "(\S+)" "memory" "(\S+)"\) "limits" \(dict "cpu" "(\S+)" "memory" "(\S+)"\)\)`).FindStringSubmatch(seed)
	if def == nil {
		t.Fatal("admin-seed default resources literal not found — re-point the pin")
	}
	sameShape(t, "newapi admin-seed", ret["bp-newapi-admin-seed"].Containers[0], containerShape{RequestsCPU: def[1], RequestsMemory: def[2], LimitsCPU: def[3], LimitsMemory: def[4]})
	promote := seed[strings.Index(seed, "- name: admin-promote"):]
	sameShape(t, "newapi admin-promote", ret["bp-newapi-admin-promote"].Containers[0], firstInlineShape(t, "admin-promote", promote))
	sync := readRepo(t, "platform", "newapi", "chart", "templates", "database-secret-sync-job.yaml")
	sameShape(t, "newapi db-dsn-sync", ret["bp-newapi-db-dsn-sync"].Containers[0], firstInlineShape(t, "db-dsn-sync", sync[strings.Index(sync, "- name: sync"):]))

	if len(platformTransients) != 1 {
		t.Errorf("platformTransients has %d rows, this test pins 1 — add the new row's source pin here", len(platformTransients))
	}
	if n := len(modelled) - len(platformTransients); n != 3 {
		t.Errorf("the retiring releases carry %d transient rows, this test pins 3 — add the new row's source pin here", n)
	}
	// The largest hook is the one that wedged hw307; if a bigger one lands
	// the headroom grows with it (TestPlatformQuota_PinnedFigures).
	th := transientHeadroomFor(planQuota("m"))
	if th.RequestsCPU.Cmp(mustQ(t, "", "250m")) <= 0 {
		t.Errorf("transient headroom requests.cpu %s does not exceed the keycloak-config-cli hook alone (250m)", th.RequestsCPU.String())
	}
}

// firstInlineShape reads the first resources block written literally in a
// template fragment; a missing block is fatal, never read as zero.
func firstInlineShape(t *testing.T, what, block string) containerShape {
	t.Helper()
	m := inlineResourcesRe.FindStringSubmatch(block)
	if m == nil {
		t.Fatalf("%s: no literal requests/limits block", what)
	}
	return containerShape{RequestsCPU: m[1], RequestsMemory: m[2], LimitsCPU: m[3], LimitsMemory: m[4]}
}

// TestPlatformStack_SurgeMatchesController: a Deployment on RollingUpdate
// surges one pod; a StatefulSet or the CNPG instance does not. The retiring
// releases' rows are held to the same rule while they exist.
func TestPlatformStack_SurgeMatchesController(t *testing.T) {
	t.Parallel()
	deployment := map[string][]string{
		wlOIDCGate:           {"products", "agenity", "chart", "templates", "oidc-gate.yaml"},
		"bp-newapi-<hash>":   {"platform", "newapi", "chart", "templates", "deployment.yaml"},
		"bp-openclaw-<hash>": {"platform", "openclaw", "chart", "templates", "controller-deployment.yaml"},
	}
	stack, _ := modelledPlatform(retiring)
	surging := 0
	for _, w := range stack {
		f, isDeploy := deployment[w.Name]
		if w.Surge != isDeploy {
			t.Errorf("%s: Surge=%v, want %v (Deployments surge, StatefulSets/CNPG do not)", w.Name, w.Surge, isDeploy)
		}
		if !isDeploy {
			continue
		}
		surging++
		src := readRepo(t, f...)
		if !strings.Contains(src, "kind: Deployment") {
			t.Errorf("%s: %s no longer renders a Deployment", w.Name, strings.Join(f, "/"))
		}
		if strings.Contains(src, "type: Recreate") {
			t.Errorf("%s: %s now uses Recreate — it no longer surges; drop the Surge flag", w.Name, strings.Join(f, "/"))
		}
	}
	if surging != 3 {
		t.Errorf("vacuity: %d surging workloads, want 3 (the oidc-gate and the two retiring Deployments)", surging)
	}
}

// ─── 4. FIGURES ──────────────────────────────────────────────────────────────

// wantPlatformQuota: vcluster-0 500m/1Gi + stack (2560m/4704Mi, 2560m/4704Mi) +
// transient headroom = largest hook (keycloak-config-cli 250m/256Mi) + one
// surge replica of the only surging workload (the oidc-gate pod 50m/64Mi) =
// 300m/320Mi requests and limits. Identical on every plan for the reason
// TestPlatformStackOverhead_PinnedFigures gives.
var wantPlatformQuota = map[string]string{
	"requests.cpu": "3360m", "requests.memory": "6048Mi", "limits.cpu": "3360m", "limits.memory": "6048Mi",
}

func TestPlatformQuota_PinnedFigures(t *testing.T) {
	t.Parallel()
	th := transientHeadroomFor(planQuota("m"))
	for res, w := range map[string]struct {
		got  resource.Quantity
		want string
	}{
		"requests.cpu": {th.RequestsCPU, "300m"}, "requests.memory": {th.RequestsMemory, "320Mi"},
		"limits.cpu": {th.LimitsCPU, "300m"}, "limits.memory": {th.LimitsMemory, "320Mi"},
	} {
		if w.got.Cmp(mustQ(t, res, w.want)) != 0 {
			t.Errorf("transient headroom %s = %s, pinned %s", res, w.got.String(), w.want)
		}
	}
	for slug := range planQuotaTable {
		var d struct {
			Spec struct {
				Hard map[string]string `json:"hard"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(renderPlan(t, slug)["vcluster/"+platformQuotaDoc], &d); err != nil {
			t.Fatal(err)
		}
		for res, w := range wantPlatformQuota {
			if d.Spec.Hard[res] != w {
				t.Errorf("plan %q: platform-quota %s = %s, pinned %s — re-pin here AND in docs/ARCHITECTURE.md", slug, res, d.Spec.Hard[res], w)
			}
		}
	}
	// A new Organization's platform pods (requests) fit with the headroom free
	// for the hook that was refused on hw307: vcluster-0 500m + the stack
	// 2560m + the keycloak-config-cli hook 250m.
	if c := mustQ(t, "", wantPlatformQuota["requests.cpu"]); c.Cmp(mustQ(t, "", "3310m")) < 0 {
		t.Errorf("platform-quota requests.cpu %s cannot hold vcluster-0 + the stack + the keycloak hook (3310m)", c.String())
	}
}

// wantPlatformQuotaRetiring: an existing Organization still running BOTH
// retiring releases — the static table plus their rows (bp-newapi with its
// CNPG pod and three hooks, bp-openclaw's controller), which is exactly the
// figure every Organization carried before the funnel stopped writing them.
var wantPlatformQuotaRetiring = map[string]string{
	"requests.cpu": "5080m", "requests.memory": "7808Mi", "limits.cpu": "5460m", "limits.memory": "9312Mi",
}

func hardMap(h quotaHard) map[string]string {
	return map[string]string{"requests.cpu": h.RequestsCPU, "requests.memory": h.RequestsMemory,
		"limits.cpu": h.LimitsCPU, "limits.memory": h.LimitsMemory}
}

// TestPlatformQuota_RetiringRowsWhileTheyExist: platform-quota is the static
// table for an Organization without a retiring release, and gains each
// retiring release's rows while that release still runs.
func TestPlatformQuota_RetiringRowsWhileTheyExist(t *testing.T) {
	t.Parallel()
	q := planQuota("m")
	static := hardMap(platformQuotaHardFor(q, Inputs{}))
	both := hardMap(platformQuotaHardFor(q, Inputs{RetiringReleases: []string{"bp-openclaw", "bp-newapi", "bp-nothing"}}))
	newapi := hardMap(platformQuotaHardFor(q, Inputs{RetiringReleases: []string{"bp-newapi"}}))
	openclaw := hardMap(platformQuotaHardFor(q, Inputs{RetiringReleases: []string{"bp-openclaw"}}))
	for res, w := range wantPlatformQuota {
		if static[res] != w {
			t.Errorf("no retiring release: %s = %s, want the static table %s", res, static[res], w)
		}
		if both[res] != wantPlatformQuotaRetiring[res] {
			t.Errorf("both retiring releases: %s = %s, want %s", res, both[res], wantPlatformQuotaRetiring[res])
		}
		s, b := mustQ(t, res, static[res]), mustQ(t, res, both[res])
		for name, one := range map[string]string{"bp-newapi": newapi[res], "bp-openclaw": openclaw[res]} {
			o := mustQ(t, res, one)
			if o.Cmp(s) <= 0 || o.Cmp(b) >= 0 {
				t.Errorf("%s alone: %s = %s, want strictly between %s and %s", name, res, one, static[res], both[res])
			}
		}
	}
	// The rendered quota carries the same figure for an existing Organization.
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: "m",
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*",
		RetiringReleases: []string{"bp-newapi", "bp-openclaw"}})
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		Spec struct {
			Hard map[string]string `json:"hard"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(out["vcluster/"+platformQuotaDoc], &d); err != nil {
		t.Fatal(err)
	}
	for res, w := range wantPlatformQuotaRetiring {
		if d.Spec.Hard[res] != w {
			t.Errorf("rendered platform-quota %s = %s, want %s", res, d.Spec.Hard[res], w)
		}
	}
}

// TestPlatformQuota_CreditUnknownFloorsAtLive: with the pods unlistable the
// platform hard is, per resource, the larger of the live hard and the static
// table — each branch reached.
func TestPlatformQuota_CreditUnknownFloorsAtLive(t *testing.T) {
	t.Parallel()
	q := planQuota("m")
	// A new Organization: no live quota yet, so the static table.
	if got := hardMap(platformQuotaHardFor(q, Inputs{CreditUnknown: true})); !reflect.DeepEqual(got, wantPlatformQuota) {
		t.Errorf("unknown, no live quota: %v, want the static table %v", got, wantPlatformQuota)
	}
	// An existing Organization whose live quota still holds the retiring rows:
	// the live figure wins, so the running pods keep their room.
	if got := hardMap(platformQuotaHardFor(q, Inputs{CreditUnknown: true, LivePlatformQuotaHard: wantPlatformQuotaRetiring})); !reflect.DeepEqual(got, wantPlatformQuotaRetiring) {
		t.Errorf("unknown, live above the table: %v, want the live %v", got, wantPlatformQuotaRetiring)
	}
	// A live quota below the table on two sides, above on two: per resource.
	mixed := map[string]string{"requests.cpu": "1", "requests.memory": "9000Mi", "limits.cpu": "6", "limits.memory": "1Gi"}
	want := map[string]string{"requests.cpu": wantPlatformQuota["requests.cpu"], "requests.memory": "9000Mi",
		"limits.cpu": "6", "limits.memory": wantPlatformQuota["limits.memory"]}
	if got := hardMap(platformQuotaHardFor(q, Inputs{CreditUnknown: true, LivePlatformQuotaHard: mixed})); !reflect.DeepEqual(got, want) {
		t.Errorf("unknown, mixed live: %v, want %v", got, want)
	}
	// With the credit known the live figure is never read.
	if got := hardMap(platformQuotaHardFor(q, Inputs{LivePlatformQuotaHard: wantPlatformQuotaRetiring})); !reflect.DeepEqual(got, wantPlatformQuota) {
		t.Errorf("known, no retiring release: %v, want the static table %v", got, wantPlatformQuota)
	}
}

// TestRetiringReleaseOf names the retiring release a pod belongs to, and no
// release for the written stack or the customer's per-user pod.
func TestRetiringReleaseOf(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		labels map[string]string
		want   string
	}{
		{map[string]string{"app.kubernetes.io/instance": "bp-newapi", "app.kubernetes.io/name": "bp-newapi"}, "bp-newapi"},
		{map[string]string{"cnpg.io/cluster": "bp-newapi-newapi-pg"}, "bp-newapi"},
		{map[string]string{"app.kubernetes.io/name": "newapi-db-dsn-sync"}, "bp-newapi"},
		{map[string]string{"catalyst.openova.io/blueprint": "bp-newapi"}, "bp-newapi"},
		{map[string]string{"app.kubernetes.io/instance": "bp-openclaw", "app.kubernetes.io/name": "bp-openclaw"}, "bp-openclaw"},
		{map[string]string{"app.kubernetes.io/name": "bp-openclaw", "app.kubernetes.io/component": "per-user-pod", "catalyst.openova.io/blueprint": "bp-openclaw"}, ""},
		{map[string]string{"app.kubernetes.io/instance": "bp-keycloak", "app.kubernetes.io/name": "keycloak"}, ""},
		{map[string]string{"app": "vcluster", "release": "vcluster"}, ""},
		{map[string]string{"app.kubernetes.io/instance": "wordpress", "app.kubernetes.io/name": "wordpress"}, ""},
	} {
		if got := RetiringReleaseOf(c.labels); got != c.want {
			t.Errorf("RetiringReleaseOf(%v) = %q, want %q", c.labels, got, c.want)
		}
	}
}

// ─── 5. INSTALL LIST ─────────────────────────────────────────────────────────

// TestPlatformScope_OrgControllerHelmReleasesAreModelled: the org-controller's
// own tree renders exactly one HelmRelease into the namespace — the vCluster,
// whose pods are the control plane (vcluster-0 in platform-quota, coredns in
// plan-quota). A new HelmRelease here must be added to platformStack or named
// as the customer's purchase.
func TestPlatformScope_OrgControllerHelmReleasesAreModelled(t *testing.T) {
	t.Parallel()
	hrs := []string{}
	for path, b := range renderPlan(t, "m") {
		for _, doc := range strings.Split(string(b), "\n---") {
			var o struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			}
			if yaml.Unmarshal([]byte(doc), &o) == nil && o.Kind == "HelmRelease" {
				hrs = append(hrs, path+":"+o.Metadata.Name)
			}
		}
	}
	sort.Strings(hrs)
	if strings.Join(hrs, ",") != "vcluster/vcluster.yaml:vcluster" {
		t.Errorf("org-controller renders HelmReleases %v; only the vCluster is modelled (vclusterControlPlane) — add the new one to platformStack or to the purchase list", hrs)
	}
}

func keys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sorted(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

// ─── 6. CLASSLESS PLATFORM CREDIT ────────────────────────────────────────────

func renderCredit(t *testing.T, in Inputs) quotaDocFor7067 {
	t.Helper()
	in.Slug, in.DisplayName, in.Tier = "acme", "Acme", "org"
	in.SovereignFQDN, in.HostCluster, in.VClusterChartVersion = "x.example", "hz", "0.33.*"
	if in.PlanSlug == "" {
		in.PlanSlug = "m"
	}
	out, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}
	var d quotaDocFor7067
	if err := yaml.Unmarshal(out["vcluster/resourcequota.yaml"], &d); err != nil {
		t.Fatal(err)
	}
	return d
}

type quotaDocFor7067 struct {
	Metadata struct {
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		ScopeSelector *struct {
			MatchExpressions []struct {
				Operator string `json:"operator"`
			} `json:"matchExpressions"`
		} `json:"scopeSelector"`
		Hard map[string]string `json:"hard"`
	} `json:"spec"`
}

// TestPlatformScope_PlanQuotaAlwaysScopedPlusCredit: plan-quota is scoped
// NotIn the class in EVERY state — no unscoped transitional quota (the #7078
// design that wedged acmewalk307) — and its hard is plan + coredns + the
// classless platform credit.
func TestPlatformScope_PlanQuotaAlwaysScopedPlusCredit(t *testing.T) {
	t.Parallel()
	credit := PlatformCredit{
		RequestsCPU: mustQ(t, "", "3805m"), RequestsMemory: mustQ(t, "", "6736Mi"),
		LimitsCPU: mustQ(t, "", "3850m"), LimitsMemory: mustQ(t, "", "6784Mi"), Pods: 7,
	}
	for name, in := range map[string]Inputs{
		"no credit":      {},
		"credit":         {ClasslessPlatformCredit: credit},
		"credit unknown": {CreditUnknown: true, LivePlanQuotaHard: map[string]string{"requests.cpu": "5479m"}},
	} {
		d := renderCredit(t, in)
		if d.Spec.ScopeSelector == nil || len(d.Spec.ScopeSelector.MatchExpressions) != 1 || d.Spec.ScopeSelector.MatchExpressions[0].Operator != "NotIn" {
			t.Errorf("%s: plan-quota is not scoped NotIn the platform class: %+v", name, d.Spec.ScopeSelector)
		}
		if d.Metadata.Annotations["openova.io/classless-platform-credit"] == "" {
			t.Errorf("%s: plan-quota does not state its classless platform credit", name)
		}
	}
	// plan m = 334m / 1366Mi, 2 / 4Gi; coredns 20m / 64Mi, 1 / 170Mi; the
	// given applications 428m / 1154Mi, 2500m / 3328Mi (plan_quota_included.go).
	got := renderCredit(t, Inputs{ClasslessPlatformCredit: credit}).Spec.Hard
	for k, w := range map[string]string{"requests.cpu": "4587m", "requests.memory": "9320Mi", "limits.cpu": "9350m", "limits.memory": "14378Mi"} {
		if got[k] != w {
			t.Errorf("credit: plan-quota %s = %s, want %s (plan + coredns + given + credit)", k, got[k], w)
		}
	}
	zero := renderCredit(t, Inputs{}).Spec.Hard
	if zero["requests.cpu"] != "782m" || zero["requests.memory"] != "2584Mi" {
		t.Errorf("no credit: plan-quota = %v, want the plan + coredns + the given applications (782m / 2584Mi)", zero)
	}
}

// TestPlatformScope_CreditUnknownNeverShrinks: when the pods cannot be listed
// (the read RBAC lands in the same Flux apply as the first render) the hard cap
// is, per resource, the larger of the live hard and the static safe bound —
// never lower than either.
func TestPlatformScope_CreditUnknownNeverShrinks(t *testing.T) {
	t.Parallel()
	static := staticPlatformCredit(planQuota("m"))
	// plan + coredns + given + vcluster-0 + stack =
	// 354m+428m+500m+2560m / 1430Mi+1154Mi+1Gi+4704Mi …
	bound := map[string]string{"requests.cpu": "3842m", "requests.memory": "8312Mi", "limits.cpu": "8560m", "limits.memory": "13322Mi"}
	if static.Pods != len(platformStack)+1 {
		t.Errorf("static credit covers %d pods, want the stack + vcluster-0", static.Pods)
	}
	// A live hard larger on every side is kept.
	live := map[string]string{"requests.cpu": "5479m", "requests.memory": "9900Mi", "limits.cpu": "11", "limits.memory": "16Gi"}
	if got := renderCredit(t, Inputs{CreditUnknown: true, LivePlanQuotaHard: live}).Spec.Hard; !equalHard(got, live) {
		t.Errorf("unknown credit with a larger live hard: %v, want the live hard kept %v", got, live)
	}
	// The live acmewalk307 hard after #7078 (unscoped transitional) is larger
	// than the bound on every side since the stack no longer holds bp-newapi
	// and bp-openclaw (AIP-181): it is kept whole, never cut to the bound.
	acme := map[string]string{"requests.cpu": "5479m", "requests.memory": "9286Mi", "limits.cpu": "9500m", "limits.memory": "14122Mi"}
	acmeWant := acme
	if got := renderCredit(t, Inputs{CreditUnknown: true, LivePlanQuotaHard: acme}).Spec.Hard; !equalHard(got, acmeWant) {
		t.Errorf("unknown credit with the acmewalk307 live hard: %v, want per-resource max %v", got, acmeWant)
	}
	// A live hard below the bound (or none at all) never pulls it down.
	for name, l := range map[string]map[string]string{
		"smaller live": {"requests.cpu": "354m", "requests.memory": "1430Mi", "limits.cpu": "3", "limits.memory": "4266Mi"},
		"no live":      nil,
		"garbage live": {"requests.cpu": "lots"},
	} {
		if got := renderCredit(t, Inputs{CreditUnknown: true, LivePlanQuotaHard: l}).Spec.Hard; !equalHard(got, bound) {
			t.Errorf("unknown credit, %s: %v, want the static safe bound %v", name, got, bound)
		}
	}
	// Mixed: each resource takes its own maximum.
	mixed := map[string]string{"requests.cpu": "9000m", "requests.memory": "1Mi", "limits.cpu": "1", "limits.memory": "99Gi"}
	got := renderCredit(t, Inputs{CreditUnknown: true, LivePlanQuotaHard: mixed}).Spec.Hard
	want := map[string]string{"requests.cpu": "9", "requests.memory": "8312Mi", "limits.cpu": "8560m", "limits.memory": "99Gi"}
	if !equalHard(got, want) {
		t.Errorf("unknown credit, mixed live: %v, want per-resource max %v", got, want)
	}
}

func equalHard(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		x, err1 := resource.ParseQuantity(a[k])
		y, err2 := resource.ParseQuantity(v)
		if err1 != nil || err2 != nil || x.Cmp(y) != 0 {
			return false
		}
	}
	return true
}

// TestPlatformScope_ReadRBACBindsTheController: the credit's pod read is a
// namespaced Role bound to the org-controller's ServiceAccount, delivered by
// the Org's own tree — no cluster-wide pod read, no umbrella ClusterRole change.
func TestPlatformScope_ReadRBACBindsTheController(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ sa, ns, wantSA, wantNS string }{
		{"", "", DefaultControllerServiceAccount, DefaultControllerNamespace},
		{"orgctl", "ops", "orgctl", "ops"},
	} {
		out, err := Render(Inputs{Slug: "acme", PlanSlug: "m", SovereignFQDN: "x", HostCluster: "hz", VClusterChartVersion: "0.33.*",
			ControllerServiceAccount: c.sa, ControllerNamespace: c.ns})
		if err != nil {
			t.Fatal(err)
		}
		docs := strings.Split(string(out["vcluster/"+platformScopeRBACDoc]), "\n---\n")
		if len(docs) != 2 {
			t.Fatalf("platform-scope-rbac.yaml has %d documents, want Role + RoleBinding", len(docs))
		}
		var role struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Rules []struct {
				Resources []string `json:"resources"`
				Verbs     []string `json:"verbs"`
			} `json:"rules"`
		}
		var rb struct {
			Kind     string `json:"kind"`
			Subjects []struct {
				Kind, Name, Namespace string
			} `json:"subjects"`
		}
		if yaml.Unmarshal([]byte(docs[0]), &role) != nil || yaml.Unmarshal([]byte(docs[1]), &rb) != nil {
			t.Fatal("rbac does not parse")
		}
		if role.Kind != "Role" || role.Metadata.Namespace != "acme" || len(role.Rules) != 1 ||
			strings.Join(role.Rules[0].Resources, ",") != "pods" || strings.Join(role.Rules[0].Verbs, ",") != "get,list" {
			t.Errorf("Role = %+v, want a namespaced read-only pods Role in acme", role)
		}
		if rb.Kind != "RoleBinding" || len(rb.Subjects) != 1 || rb.Subjects[0].Name != c.wantSA || rb.Subjects[0].Namespace != c.wantNS {
			t.Errorf("RoleBinding subjects = %+v, want %s/%s", rb.Subjects, c.wantNS, c.wantSA)
		}
	}
}
