package clusterwrite

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

func TestOwner(t *testing.T) {
	cm := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	obj := func(labels map[string]string, refs ...metav1.OwnerReference) *unstructured.Unstructured {
		o := &unstructured.Unstructured{}
		o.SetNamespace("shop")
		o.SetLabels(labels)
		o.SetOwnerReferences(refs)
		return o
	}
	for _, c := range []struct {
		gvr   schema.GroupVersionResource
		live  *unstructured.Unstructured
		owner string
	}{
		{cm, obj(map[string]string{"kustomize.toolkit.fluxcd.io/name": "shop", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}), "Kustomization flux-system/shop"},
		{cm, obj(map[string]string{"kustomize.toolkit.fluxcd.io/name": "shop"}), "Kustomization shop"},
		{cm, obj(map[string]string{"helm.toolkit.fluxcd.io/name": "wp", "helm.toolkit.fluxcd.io/namespace": "shop"}), "HelmRelease shop/wp"},
		{cm, obj(nil, metav1.OwnerReference{APIVersion: "helm.toolkit.fluxcd.io/v2", Kind: "HelmRelease", Name: "wp"}), "HelmRelease shop/wp"},
		{cm, obj(map[string]string{"app.kubernetes.io/managed-by": "Flux"}), "Flux"},
		{schema.GroupVersionResource{Group: "apps.openova.io", Version: "v1", Resource: "applications"}, obj(nil), "the intent lock (applications.apps.openova.io)"},
		{schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}, nil, "the intent lock (helmreleases.helm.toolkit.fluxcd.io)"},
		{cm, obj(nil, metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "wp"}), ""},
		{cm, obj(map[string]string{"app.kubernetes.io/managed-by": "Helm"}), ""},
		{cm, nil, ""},
	} {
		owner, owned := Owner(c.gvr, c.live)
		if owner != c.owner || owned != (c.owner != "") {
			t.Errorf("Owner(%s, %v) = (%q, %v), want %q", c.gvr.Resource, c.live, owner, owned, c.owner)
		}
	}
}

// The locked kinds are those of the intent lock of the platform chart.
func TestLockedKindsEqualTheIntentLockOfTheChart(t *testing.T) {
	raw, err := os.ReadFile("../../../../chart/values.yaml")
	if err != nil {
		t.Fatalf("read the chart values: %v", err)
	}
	var values struct {
		IntentLock struct {
			Resources map[string][]struct {
				APIGroup  string   `json:"apiGroup"`
				Resources []string `json:"resources"`
			} `json:"resources"`
		} `json:"intentLock"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("parse the chart values: %v", err)
	}
	chart := map[schema.GroupResource]bool{}
	for _, rules := range values.IntentLock.Resources {
		for _, rule := range rules {
			for _, resource := range rule.Resources {
				chart[schema.GroupResource{Group: rule.APIGroup, Resource: resource}] = true
			}
		}
	}
	if len(chart) != len(lockedKinds) {
		t.Errorf("the chart locks %d kinds, lockedKinds has %d", len(chart), len(lockedKinds))
	}
	for gr := range chart {
		if !lockedKinds[gr] {
			t.Errorf("%s is in the intent lock of the chart and not in lockedKinds", gr)
		}
	}
}

// policyRule is a rule of a Role or ClusterRole.
type policyRule struct{ APIGroups, Resources, Verbs []string }

// writeVerbs returns the write verbs rules grant on resource of group. A rule
// reaches a kind by its group or "*" and by its resource or "*"; a subresource
// (useraccesses/status) is no write of the kind, the lock does not match it.
func writeVerbs(rules []policyRule, group, resource string) (verbs []string) {
	for _, r := range rules {
		if (slices.Contains(r.APIGroups, group) || slices.Contains(r.APIGroups, "*")) &&
			(slices.Contains(r.Resources, resource) || slices.Contains(r.Resources, "*")) {
			for _, v := range r.Verbs {
				if slices.Contains([]string{"create", "update", "patch", "delete", "deletecollection", "*"}, v) {
					verbs = append(verbs, v)
				}
			}
		}
	}
	return verbs
}

func TestWriteVerbsReachAKindByWildcardNeverBySubresource(t *testing.T) {
	a, ua := []string{"access.openova.io"}, []string{"useraccesses"}
	for _, c := range []struct {
		rule policyRule
		want string
	}{
		{policyRule{[]string{"*"}, ua, []string{"create", "get"}}, "create"},
		{policyRule{a, []string{"*"}, []string{"patch", "list"}}, "patch"},
		{policyRule{a, ua, []string{"update", "delete", "deletecollection", "*", "watch"}}, "update delete deletecollection *"},
		{policyRule{a, []string{"useraccesses/status"}, []string{"update"}}, ""},
		{policyRule{[]string{"other.io"}, ua, []string{"create"}}, ""},
	} {
		if got := strings.Join(writeVerbs([]policyRule{c.rule}, a[0], ua[0]), " "); got != c.want {
			t.Errorf("writeVerbs(%v) = %q, want %q", c.rule, got, c.want)
		}
	}
}

// chartRolesOf returns, by "Kind/name", the rules of every Role and
// ClusterRole a binding of the templates under dir gives ServiceAccount sa.
// It reads every YAML document of every template as text, without template
// comments and lines of template actions; the controllers' name helper is
// written out as _helpers.tpl defines it and any other inline action becomes a
// plain word. Read so, a rule an include pulls in, a range builds or a value
// sets would be lost, so a template action in the rules of a bound role is an
// error, as is a bound role no template holds.
func chartRolesOf(dir, sa string) (map[string][]policyRule, error) {
	comment, action := regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`), regexp.MustCompile(`\{\{[^}]*\}\}`)
	fullname := regexp.MustCompile(`\{\{-? include "controllers\.fullname" "([a-z]+)" -?\}\}`)
	opens, ends := regexp.MustCompile(`^\{\{-?\s*(if|range|with|define|block)\b`), regexp.MustCompile(`^\{\{-?\s*end\b`)
	all, built, roles, bound, errs := map[string][]policyRule{}, map[string]string{}, map[string][]policyRule{}, []string{}, []error{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".yaml" {
			return err
		}
		raw, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return err
		}
		depth := 0 // the blocks open at this line of the file
		for _, doc := range strings.Split(fullname.ReplaceAllString(string(comment.ReplaceAll(raw, nil)), "catalyst-$1-controller"), "\n---") {
			kept, inRules, rulesDepth, actionInRules := []string{}, false, 0, ""
			for _, l := range strings.Split(doc, "\n") {
				t := strings.TrimSpace(l)
				if l == "rules:" {
					inRules, rulesDepth = true, depth
				} else if l != "" && !strings.ContainsAny(l[:1], " -#{") {
					inRules = false
				}
				if ends.MatchString(t) {
					depth--
				} else if opens.MatchString(t) {
					depth++
				}
				// Only the end of a block opened before the rules may stand in them.
				if inRules && actionInRules == "" && strings.Contains(l, "{{") && (!ends.MatchString(t) || depth >= rulesDepth) {
					actionInRules = t
				}
				if !strings.HasPrefix(t, "{{") {
					kept = append(kept, l)
				}
			}
			doc = action.ReplaceAllString(strings.Join(kept, "\n"), "template")
			var o struct {
				Kind     string
				Metadata struct{ Name string }
				RoleRef  struct{ Kind, Name string }
				Subjects []struct{ Kind, Name string }
				Rules    []policyRule
			}
			if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
				if strings.Contains(doc, "roleRef:") {
					errs = append(errs, fmt.Errorf("%s: a binding does not parse: %w", path, err))
				}
				continue
			}
			if actionInRules != "" {
				built[o.Kind+"/"+o.Metadata.Name] = path + ": " + actionInRules
			}
			all[o.Kind+"/"+o.Metadata.Name] = append(all[o.Kind+"/"+o.Metadata.Name], o.Rules...)
			for _, s := range o.Subjects {
				if s.Kind == "ServiceAccount" && s.Name == sa {
					bound = append(bound, o.RoleRef.Kind+"/"+o.RoleRef.Name)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the chart templates: %w", err)
	}
	for _, name := range bound {
		if _, found := all[name]; !found {
			errs = append(errs, fmt.Errorf("a binding gives %s the role %s and no template holds that role", sa, name))
		}
		if at := built[name]; at != "" {
			errs = append(errs, fmt.Errorf("%s: the rules of %s, bound to %s, hold a template action; read as text they would be short", at, name, sa))
		}
		roles[name] = all[name]
	}
	return roles, errors.Join(errs...)
}

func TestChartRolesOfRefusesATemplateActionInTheRulesOfABoundRole(t *testing.T) {
	const head = "{{- if .Values.on }}\nkind: ClusterRole\nmetadata:\n  name: r\nrules:\n  - apiGroups: [\"a.io\"]\n    resources: [\"things\"]\n"
	const tail = "{{- end }}\n---\nkind: ClusterRoleBinding\nroleRef:\n  kind: ClusterRole\n  name: r\nsubjects:\n  - kind: ServiceAccount\n    name: s\n"
	for name, rules := range map[string]string{
		"plain":   "    verbs: [\"get\"]\n",
		"range":   "    verbs: [\"get\"]\n{{- range .Values.more }}\n  - apiGroups: [\"a.io\"]\n    resources: [\"things\"]\n    verbs: [\"create\"]\n{{- end }}\n",
		"include": "    verbs: [\"get\"]\n{{- include \"more.rules\" . | nindent 2 }}\n",
		"value":   "    verbs: [\"get\", {{ .Values.verb | quote }}]\n",
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "r.yaml"), []byte(head+rules+tail), 0o600); err != nil {
			t.Fatal(err)
		}
		roles, err := chartRolesOf(dir, "s")
		if (err == nil) != (name == "plain") || (err == nil && len(roles["ClusterRole/r"]) != 1) {
			t.Errorf("%s: chartRolesOf = %v, %v; want one rule and no error only for plain", name, roles, err)
		}
	}
}

// The organization-controller only reads the owner grants and the
// useraccess-controller writes only their status: no role bound to either
// account gains a write verb on useraccesses, which Git owns at stage access.
func TestControllersHaveNoWriteVerbOnUserAccesses(t *testing.T) {
	for _, sa := range []string{"catalyst-organization-controller", "catalyst-useraccess-controller"} {
		roles, err := chartRolesOf("../../../../chart/templates", sa)
		if err != nil || len(roles["ClusterRole/"+sa]) == 0 {
			t.Fatalf("the walk of the chart finds no rule of ClusterRole/%s bound to it: %v", sa, err)
		}
		for role, rules := range roles {
			for _, verb := range writeVerbs(rules, "access.openova.io", "useraccesses") {
				t.Errorf("%s of %s grants %s on useraccesses.access.openova.io", role, sa, verb)
			}
		}
	}
}

// catalyst-api grants no write verb on a kind of a stage the chart sets to
// deny: Git owns those kinds and Flux writes them. The rules are those of
// every Role and ClusterRole a binding of the chart gives catalyst-api's
// ServiceAccount. This is the chart's side of step 4 of gate check CTL-G04.
func TestCatalystAPIHasNoWriteVerbOnAKindAtDeny(t *testing.T) {
	raw, err := os.ReadFile("../../../../chart/values.yaml")
	if err != nil {
		t.Fatalf("read the chart values: %v", err)
	}
	var values struct {
		IntentLock struct {
			Stages    map[string]string `json:"stages"`
			Resources map[string][]struct {
				APIGroup  string   `json:"apiGroup"`
				Resources []string `json:"resources"`
			} `json:"resources"`
		} `json:"intentLock"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("parse the chart values: %v", err)
	}
	// The walk finds both roles; the binding of the Role is the second
	// document of a file that opens with a template comment.
	roles, err := chartRolesOf("../../../../chart/templates", "catalyst-api-cutover-driver")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ClusterRole/catalyst-api-cutover-driver", "Role/catalyst-api-mesh-agent-status"} {
		if len(roles[name]) == 0 {
			t.Fatalf("the walk of the chart finds no rule of %s bound to catalyst-api", name)
		}
	}
	denied := 0
	for stage, action := range values.IntentLock.Stages {
		if action != "deny" {
			continue
		}
		for _, kinds := range values.IntentLock.Resources[stage] {
			for _, kind := range kinds.Resources {
				denied++
				for role, rules := range roles {
					for _, verb := range writeVerbs(rules, kinds.APIGroup, kind) {
						t.Errorf("stage %s is deny and %s of catalyst-api grants %s on %s.%s", stage, role, verb, kind, kinds.APIGroup)
					}
				}
			}
		}
	}
	if denied == 0 {
		t.Fatal("the chart sets no kind to deny: nothing was checked")
	}
}

func TestOwnerTierAndActor(t *testing.T) {
	for claims, want := range map[*auth.Claims]bool{
		nil:               true,
		{Tier: " Owner "}: true,
		{RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner"}}}:                true,
		{Tier: "admin", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}: false,
		{}: false,
	} {
		if OwnerTier(claims) != want {
			t.Errorf("OwnerTier(%+v) != %v", claims, want)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	if a := Actor(&auth.Claims{Sub: "u-1"}, r); a != "u-1" {
		t.Errorf("Actor with a subject only = %q", a)
	}
	if a := Actor(nil, r); a != "operator" {
		t.Errorf("Actor without claims or header = %q", a)
	}
	r.Header.Set("X-User-Email", "ops@example.test")
	if a := Actor(nil, r); a != "ops@example.test" {
		t.Errorf("Actor from the header = %q", a)
	}
}

type recorder struct {
	events []audit.Event
	err    error
}

func (p *recorder) Publish(_ context.Context, ev audit.Event) error {
	p.events = append(p.events, ev)
	return p.err
}

func request(tier string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	return r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, &auth.Claims{Tier: tier, Email: "owner@example.test"}))
}

var write = Write{Cluster: "alpha", Verb: "scale", Resource: "deployments", Namespace: "shop", Name: "wp", Reason: "load test of the shop"}

func TestBreakGlassRefuses(t *testing.T) {
	short := write
	short.Reason = " too short "
	for _, c := range []struct {
		tier  string
		wr    Write
		bus   *audit.Bus
		code  int
		error string
	}{
		{"admin", write, audit.NewBus(audit.BusConfig{Publisher: &recorder{}}), 403, "break-glass-owner-only"},
		{"owner", short, audit.NewBus(audit.BusConfig{Publisher: &recorder{}}), 400, "break-glass-reason-required"},
		{"owner", write, audit.NewBus(audit.BusConfig{}), 503, "audit-unavailable"},
		{"owner", write, audit.NewBus(audit.BusConfig{Publisher: &recorder{err: errors.New("no responders")}}), 503, "audit-unavailable"},
	} {
		rec := httptest.NewRecorder()
		if _, ok := BreakGlass(rec, request(c.tier), c.bus, c.wr); ok || rec.Code != c.code ||
			!strings.Contains(rec.Body.String(), `"error":"`+c.error+`"`) {
			t.Errorf("tier %s: got ok=%v %d %s, want %d %s", c.tier, ok, rec.Code, rec.Body.String(), c.code, c.error)
		}
	}
	rec := httptest.NewRecorder()
	if finish, ok := BreakGlass(rec, request("owner"), nil, write); !ok || rec.Body.Len() != 0 {
		t.Errorf("without a bus the write must go ahead: %d %s", rec.Code, rec.Body.String())
	} else {
		finish(context.Background(), nil)
	}
}

// Both rules record an intent event before the write and a result event
// after it.
func TestBreakGlassAndOperationRecordIntentThenResult(t *testing.T) {
	for _, c := range []struct {
		start      func(*audit.Bus) (Finish, bool)
		auditType  string
		detail     string
		writeError error
	}{
		{func(b *audit.Bus) (Finish, bool) {
			return BreakGlass(httptest.NewRecorder(), request("owner"), b, write)
		},
			"break-glass", "scale deployments shop/wp: load test of the shop", nil},
		{func(b *audit.Bus) (Finish, bool) {
			return Operation(httptest.NewRecorder(), request("admin"), b, Op{Cluster: "alpha", Name: "restart", Target: "deployments shop/wp"})
		}, "operation-restart", "restart deployments shop/wp", errors.New("conflict")},
	} {
		pub := &recorder{}
		finish, ok := c.start(audit.NewBus(audit.BusConfig{Publisher: pub}))
		if !ok || len(pub.events) != 1 {
			t.Fatalf("%s: ok=%v events=%d", c.auditType, ok, len(pub.events))
		}
		intent := pub.events[0]
		if intent.AuditType != c.auditType || intent.Phase != audit.PhaseIntent || intent.Actor != "owner@example.test" ||
			intent.SovereignID != "alpha" || intent.Detail != c.detail || intent.ID == "" {
			t.Fatalf("%s: intent event %+v", c.auditType, intent)
		}
		finish(context.Background(), c.writeError)
		want := map[bool]string{true: "ok", false: "error"}[c.writeError == nil]
		if len(pub.events) != 2 || pub.events[1].Phase != audit.PhaseResult || pub.events[1].Result != want ||
			pub.events[1].ID == intent.ID || !strings.Contains(pub.events[1].Detail, "(intent "+intent.ID+")") {
			t.Fatalf("%s: result event %+v", c.auditType, pub.events)
		}
	}
	rec := httptest.NewRecorder()
	if _, ok := Operation(rec, request("admin"), audit.NewBus(audit.BusConfig{}), Op{Name: "exec"}); ok || rec.Code != 503 {
		t.Fatalf("an operation without a durable record must not run: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAllowRefusesAGitOwnedObjectFirst(t *testing.T) {
	rec := httptest.NewRecorder()
	gvr := schema.GroupVersionResource{Group: "dr.openova.io", Version: "v1", Resource: "continuums"}
	if _, ok := Allow(rec, request("owner"), nil, gvr, nil, write); ok || rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), `"error":"managed-by-git"`) ||
		!strings.Contains(rec.Body.String(), `"owner":"the intent lock (continuums.dr.openova.io)"`) {
		t.Fatalf("got ok=%v %d %s", ok, rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	if _, ok := Allow(rec, request("owner"), nil, schema.GroupVersionResource{Version: "v1", Resource: "pods"}, nil, write); !ok {
		t.Fatalf("an object that Git does not own was refused: %d %s", rec.Code, rec.Body.String())
	}
}
