package render

import (
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// request is one call of the release account to the API server.
type request struct{ verb, group, resource, name, namespace string }

// may answers as the API server's RBAC authorizer does: a RoleBinding gives
// the rules of its Role in its own namespace, a ClusterRoleBinding gives the
// rules of its ClusterRole everywhere, and what no rule gives is refused.
func may(t *testing.T, objs []*unstructured.Unstructured, accountNamespace string, req request) bool {
	t.Helper()
	rules := map[string][]interface{}{}
	for _, o := range objs {
		if k := o.GetKind(); k == "Role" || k == "ClusterRole" {
			rules[k+"/"+o.GetNamespace()+"/"+o.GetName()], _, _ = unstructured.NestedSlice(o.Object, "rules")
		}
	}
	has := func(m map[string]interface{}, key, want string) bool {
		list, _ := m[key].([]interface{})
		for _, v := range list {
			if v == want || v == "*" {
				return true
			}
		}
		return false
	}
	for _, o := range objs {
		kind := o.GetKind()
		if kind != "RoleBinding" && kind != "ClusterRoleBinding" {
			continue
		}
		if kind == "RoleBinding" && (req.namespace == "" || o.GetNamespace() != req.namespace) {
			continue
		}
		subjects, _, _ := unstructured.NestedSlice(o.Object, "subjects")
		bound := false
		for _, s := range subjects {
			m := s.(map[string]interface{})
			bound = bound || (m["kind"] == "ServiceAccount" && m["name"] == ReleaseAccountName && m["namespace"] == accountNamespace)
		}
		refKind, _, _ := unstructured.NestedString(o.Object, "roleRef", "kind")
		refName, _, _ := unstructured.NestedString(o.Object, "roleRef", "name")
		ns := ""
		if refKind == "Role" {
			ns = o.GetNamespace()
		}
		if !bound {
			continue
		}
		for _, r := range rules[refKind+"/"+ns+"/"+refName] {
			m := r.(map[string]interface{})
			if !has(m, "verbs", req.verb) || !has(m, "apiGroups", req.group) || !has(m, "resources", req.resource) {
				continue
			}
			if _, named := m["resourceNames"]; named && !has(m, "resourceNames", req.name) {
				continue
			}
			return true
		}
	}
	return false
}

func accountObjects(t *testing.T, namespace string) []*unstructured.Unstructured {
	t.Helper()
	data, err := ReleaseAccountFile(namespace)
	if err != nil {
		t.Fatal(err)
	}
	objs, err := ParseRegionFile(data)
	if err != nil {
		t.Fatal(err)
	}
	return objs
}

// A release writes into its Organization's namespace and nowhere else. Both
// Organizations' accounts are on the cluster, as they are on a Sovereign.
func TestReleaseAccountWritesOnlyItsOwnNamespace(t *testing.T) {
	objs := append(accountObjects(t, "acme"), accountObjects(t, "globex")...)
	allowed := []request{
		{"create", "apps", "deployments", "", "acme"},
		{"patch", "", "secrets", "", "acme"},
		{"delete", "gateway.networking.k8s.io", "httproutes", "", "acme"},
		{"create", "rbac.authorization.k8s.io", "rolebindings", "", "acme"},
		// what a chart looks up while it renders
		{"list", "", "nodes", "", ""},
		{"get", "orgs.openova.io", "organizations", "acme", ""},
	}
	refused := []request{
		// another Organization's namespace, and the platform's
		{"create", "apps", "deployments", "", "globex"},
		{"get", "", "secrets", "", "globex"},
		{"create", "", "configmaps", "", "flux-system"},
		{"create", "", "pods", "", "kube-system"},
		// cluster-scoped kinds
		{"create", "", "namespaces", "", ""},
		{"patch", "", "nodes", "", ""},
		{"create", "rbac.authorization.k8s.io", "clusterroles", "", ""},
		{"create", "rbac.authorization.k8s.io", "clusterrolebindings", "", ""},
		{"create", "apiextensions.k8s.io", "customresourcedefinitions", "", ""},
		{"create", "admissionregistration.k8s.io", "validatingwebhookconfigurations", "", ""},
		{"get", "orgs.openova.io", "organizations", "globex", ""},
		{"list", "orgs.openova.io", "organizations", "", ""},
		// the platform's own objects, also in its own namespace
		{"create", "helm.toolkit.fluxcd.io", "helmreleases", "", "acme"},
		{"create", "kustomize.toolkit.fluxcd.io", "kustomizations", "", "acme"},
		{"create", "source.toolkit.fluxcd.io", "gitrepositories", "", "acme"},
		{"create", "apps.openova.io", "applications", "", "acme"},
		{"create", "gateway.networking.k8s.io", "gateways", "", "acme"},
		{"patch", "", "resourcequotas", "", "acme"},
		// the verbs that would widen the account itself
		{"escalate", "rbac.authorization.k8s.io", "roles", "", "acme"},
		{"bind", "rbac.authorization.k8s.io", "roles", "", "acme"},
		{"impersonate", "", "serviceaccounts", "", "acme"},
		{"create", "", "serviceaccounts/token", "", "acme"},
	}
	for _, q := range allowed {
		if !may(t, objs, "acme", q) {
			t.Errorf("refused, a chart needs it: %+v", q)
		}
	}
	for _, q := range refused {
		if may(t, objs, "acme", q) {
			t.Errorf("allowed: %+v", q)
		}
	}
}

func TestSetReleaseAccount(t *testing.T) {
	release := func(spec map[string]interface{}) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "HelmRelease", "spec": spec}}
		u.SetNamespace("acme")
		u.SetName("web")
		return u
	}
	ok := release(map[string]interface{}{"targetNamespace": "acme"})
	other := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "Continuum", "spec": map[string]interface{}{}}}
	if err := SetReleaseAccount([]*unstructured.Unstructured{ok, other}, "acme"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedString(ok.Object, "spec", "serviceAccountName"); got != ReleaseAccountName {
		t.Errorf("serviceAccountName = %q", got)
	}
	if _, has, _ := unstructured.NestedString(other.Object, "spec", "serviceAccountName"); has {
		t.Error("an object that is no HelmRelease was changed")
	}
	for name, bad := range map[string]*unstructured.Unstructured{
		"another target namespace":  release(map[string]interface{}{"targetNamespace": "globex"}),
		"another storage namespace": release(map[string]interface{}{"storageNamespace": "globex"}),
		"no spec":                   {Object: map[string]interface{}{"kind": "HelmRelease"}},
	} {
		if err := SetReleaseAccount([]*unstructured.Unstructured{bad}, "acme"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// installableUnlisted are the Blueprints a sovereign-admin installs into an
// Organization's namespace although they are not listed for Organizations.
var installableUnlisted = []string{
	"platform/capability-probe", "platform/librechat", "platform/nemo-guardrails", "platform/object-bucket",
	"platform/object-bucket-managed", "platform/postgres-managed", "platform/qa-app", "platform/valkey",
	"platform/virtual-machine", "products/openova-mcp",
}

// notByARelease are the objects a chart's templates hold that the release of
// an Application never brings.
var notByARelease = map[string]string{
	"platform/nats-jetstream Account":  "only the platform's own instance renders it, with the accounts of the platform's services; an Application's release has platformInstance: false (templates/bus-accounts.yaml)",
	"platform/nats-jetstream Consumer": "only the platform's own instance renders it, as the reader of the bus's own test; an Application's release has platformInstance: false (templates/streams.yaml)",
	"platform/nats-jetstream Stream":   "only the platform's own instance renders it; an Application's release has platformInstance: false from the Blueprint, whose configSchema offers no other value (templates/streams.yaml)",
	"platform/postgres Application":    "only a kit slot registers itself (templates/application-cr.yaml)",
	"platform/postgres Config":         "a kubeconfig in the text of a ConfigMap, no object (templates/retire-gate.yaml)",
	"platform/postgres Continuum":      "an Application's Continuum comes with its region file, not with the chart (templates/continuum.yaml)",
	"platform/valkey Application":      "only a kit slot registers itself (templates/application-cr.yaml)",
}

var (
	topAPIVersion = regexp.MustCompile(`(?m)^apiVersion:\s*["']?([^\s"']+)`)
	topKind       = regexp.MustCompile(`^kind:\s*["']?([A-Za-z]+)`)
	flowRule      = regexp.MustCompile(`(?s)apiGroups:\s*\[([^\]]*)\]\s*\n\s*resources:\s*\[([^\]]*)\]\s*\n(?:\s*resourceNames:[^\n]*\n(?:\s+- [^\n]*\n)*)?\s*verbs:\s*\[([^\]]*)\]`)
)

// TestReleaseAccountCoversTheCatalog reads the templates of every Blueprint an
// Application may install, with the library charts they use: each kind they
// hold, and each right their Roles grant (the API server lets an account grant
// only what it holds), must be a right of the release account.
func TestReleaseAccountCoversTheCatalog(t *testing.T) {
	root := os.DirFS("../../../../..")
	objs := accountObjects(t, "acme")
	charts := append([]string(nil), installableUnlisted...)
	for _, glob := range []string{"platform/*/blueprint.yaml", "products/*/blueprint.yaml"} {
		files, err := fs.Glob(root, glob)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			var bp struct {
				Spec struct {
					Visibility string `json:"visibility"`
				} `json:"spec"`
			}
			raw, err := fs.ReadFile(root, f)
			if err != nil {
				t.Fatal(err)
			}
			if err := yaml.Unmarshal(raw, &bp); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			if bp.Spec.Visibility == "listed" {
				charts = append(charts, path.Dir(f))
			}
		}
	}
	if len(charts) < len(installableUnlisted)+10 {
		t.Fatalf("found only %d charts: %v", len(charts), charts)
	}
	used := map[string]bool{}
	for _, chart := range charts {
		for _, dir := range append([]string{chart}, libraryCharts(t, root, chart)...) {
			for file, text := range templates(t, root, dir) {
				for _, doc := range documents(text) {
					group, kind := doc.group, doc.kind
					if reason := notByARelease[dir+" "+kind]; reason != "" {
						used[dir+" "+kind] = true
						continue
					}
					if !may(t, objs, "acme", request{"create", group, plural(kind), "", "acme"}) {
						t.Errorf("%s: %s brings %s %s, which the release account may not write", chart, file, group, kind)
					}
					if kind != "Role" {
						continue
					}
					rules := flowRule.FindAllStringSubmatch(doc.text, -1)
					if len(rules) != strings.Count(doc.text, "apiGroups:") {
						t.Errorf("%s: %s: %d of %d rules of a Role could be read; write apiGroups, resources, verbs as [lists]", chart, file, len(rules), strings.Count(doc.text, "apiGroups:"))
					}
					for _, r := range rules {
						for _, g := range words(r[1]) {
							for _, res := range words(r[2]) {
								for _, verb := range words(r[3]) {
									if !may(t, objs, "acme", request{verb, g, res, "", "acme"}) {
										t.Errorf("%s: %s grants %s on %s/%s, which the release account does not hold", chart, file, verb, g, res)
									}
								}
							}
						}
					}
				}
			}
		}
	}
	for k := range notByARelease {
		if !used[k] {
			t.Errorf("notByARelease names %q, which no chart holds", k)
		}
	}
}

type document struct{ group, kind, text string }

func documents(text string) []document {
	at := topAPIVersion.FindAllStringSubmatchIndex(text, -1)
	var out []document
	for i, m := range at {
		end := len(text)
		if i+1 < len(at) {
			end = at[i+1][0]
		}
		body := text[m[0]:end]
		kind := ""
		for _, line := range strings.Split(body, "\n") {
			if k := topKind.FindStringSubmatch(line); k != nil {
				kind = k[1]
				break
			}
		}
		if kind == "" {
			continue
		}
		group, _, found := strings.Cut(text[m[2]:m[3]], "/")
		if !found {
			group = ""
		}
		out = append(out, document{group, kind, body})
	}
	return out
}

func words(list string) []string {
	var out []string
	for _, w := range strings.Split(list, ",") {
		out = append(out, strings.Trim(strings.TrimSpace(w), `"'`))
	}
	return out
}

func plural(kind string) string {
	k := strings.ToLower(kind)
	switch {
	case k == "endpoints":
		return k
	case strings.HasSuffix(k, "y"):
		return strings.TrimSuffix(k, "y") + "ies"
	case strings.HasSuffix(k, "s"):
		return k + "es"
	}
	return k + "s"
}

// libraryCharts are the charts of this repository that chart depends on.
func libraryCharts(t *testing.T, root fs.FS, chart string) []string {
	t.Helper()
	raw, err := fs.ReadFile(root, chart+"/chart/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Dependencies []struct {
			Name string `json:"name"`
		} `json:"dependencies"`
	}
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range c.Dependencies {
		dir := "platform/" + strings.TrimPrefix(d.Name, "bp-")
		if _, err := fs.Stat(root, dir+"/chart/templates"); err == nil && strings.HasPrefix(d.Name, "bp-") {
			out = append(out, dir)
		}
	}
	sort.Strings(out)
	return out
}

func templates(t *testing.T, root fs.FS, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := fs.WalkDir(root, dir+"/chart/templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if ext := path.Ext(p); ext != ".yaml" && ext != ".yml" && ext != ".tpl" {
			return nil
		}
		b, err := fs.ReadFile(root, p)
		out[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
