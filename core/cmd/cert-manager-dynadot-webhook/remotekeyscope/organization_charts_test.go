package remotekeyscope

// The charts of an Organization under the remote-key rule (SEC-632): every
// ExternalSecret and PushSecret that a chart renders in an Organization's
// namespace must be admitted, or its install fails there. The charts are read
// from the tree: a blueprint of the catalog (visibility: listed) and a chart
// the organization controller installs, each with a template of such an object.
// A new one without values below fails the test, and so does a template that
// no values below render, unless notInOrganization says why it never does.

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
)

const (
	organization = "acme"
	// organizationInstalls is the part of the organization controller that
	// writes the HelmReleases of an Organization's namespace.
	organizationInstalls = repoRoot + "/core/controllers/organization/internal/gitops/org_tenant.go"
	// the label of the peer stores of bp-external-secrets-stores.
	storeScopeLabel, peerScope = "catalyst.openova.io/store-scope", "peer-region"
)

var (
	listedRE    = regexp.MustCompile(`(?m)^ {2}visibility: listed\b`)
	installRE   = regexp.MustCompile(`(?m)^\s+chart: (bp-[a-z0-9-]+)\s*$`)
	nameRE      = regexp.MustCompile(`(?m)^name: (\S+)`)
	secretObjRE = regexp.MustCompile(`(?m)^\s*kind: (ExternalSecret|PushSecret)\s*$|include "openova\.(dbBinder|generatedSecrets)"`)
	sourceRE    = regexp.MustCompile(`(?m)^# Source: [^/]+/(templates/\S+)$`)

	// application is what the catalog's install writes into every release.
	application = []string{"openova.application.name=blog", "openova.application.namespace=" + organization}
	regions     = []string{
		"openova.topology.mode=active-hot-standby", "openova.topology.self=ra", "openova.topology.primary=ra",
		"openova.topology.peers={rb}", "database.topology.promotion.mechanism=manual",
	}
)

// organizationValues holds, per chart, the values (--set) of its renders. All
// renders of a chart together must reach each of its templates that holds an
// ExternalSecret or a PushSecret.
var organizationValues = map[string][][]string{
	"bp-keycloak": {{
		"realmConfig.tenant.enabled=true", "realmConfig.tenant.realmName=org-acme",
		"realmConfig.tenant.parentDomain=example.works", "realmConfig.tenant.subdomain=acme",
		"gateway.host=keycloak.acme.example.works",
	}},
	"bp-wordpress-tenant": {
		slices.Concat(application, []string{"smeDomain=acme.example.local", "adminUser.email=admin@acme.example.local"}),
		slices.Concat(application, regions, []string{
			"smeDomain=acme.example.local", "adminUser.email=admin@acme.example.local",
			"keycloak.realmURL=https://keycloak.acme.example.works/realms/org-acme",
		}),
	},
	"bp-postgres": {
		slices.Concat(application, []string{"databases[0].name=blog", "databases[0].owner=blog"}),
		slices.Concat(application, regions, []string{
			"databases[0].name=blog", "databases[0].owner=blog",
			"topology.crossRegion=true", "topology.primary.region=ra", "topology.replica.region=rb",
			"databaseCredentials.static[0].serviceAccount=blog", "databaseCredentials.static[0].database=blog",
			"databaseCredentials.static[0].role=blog_user", "databaseCredentials.static[0].setRole=blog",
		}),
	},
	"bp-stalwart-tenant": {slices.Concat(application, []string{
		"keycloak.oidcExternalSecret.enabled=true",
		"keycloak.oidcExternalSecret.remoteRef.key=openova/apps/acme/stalwart/oidc",
	})},
	"bp-temporal": {slices.Concat(application, []string{
		"catalystOverlay.auth.enabled=true", "catalystOverlay.auth.keycloak.realm=acme",
		"sovereign.fqdn=example.works", "org.slug=acme",
	})},
	"bp-langfuse": {slices.Concat(application, []string{
		"oidc.enabled=true", "oidc.realm=acme", "sovereign.fqdn=example.works", "org.slug=acme",
	})},
	"bp-matrix": {slices.Concat(application, []string{"oidc.enabled=true", "oidc.realm=acme"})},
	"bp-agenity": {slices.Concat(application, []string{
		"sovereignFqdn=example.works", "httpRoute.hostnames[0]=agenity.acme.example.works",
		"oidcGate.allowedGroups[0]=acme",
	})},
	"bp-nats-jetstream": {
		slices.Concat(application, natsProduct),
		slices.Concat(application, natsProduct, []string{"productInstance.servers=3"}),
	},
}

// natsProduct is spec.manifests.values of the Blueprint bp-nats-jetstream, which
// every install from the catalog gets: the instance of a product (ADR-0041).
var natsProduct = []string{
	"platformInstance=false",
	"generatedSecrets.nats-client.delivery=mounted", "generatedSecrets.nats-client.epoch=1",
	"generatedSecrets.nats-client.length=32", "generatedSecrets.nats-client.scope=shared",
	"generatedSecrets.nats-client.sharedAcrossRegions=false", "generatedSecrets.nats-client.perRelease=true",
}

// notInOrganization names the templates that hold such an object and render none
// in an Organization, with the reason.
var notInOrganization = map[string]map[string]string{
	"bp-keycloak": {
		"templates/generated-secrets.yaml": "the platform's own realm (bp-keycloak.sovereignMode) alone",
	},
	"bp-wordpress-tenant": {
		"templates/db-credentials.yaml": "a binder of one region in its own namespace: a Job, no store entry",
	},
	"bp-nats-jetstream": {
		"templates/product-credential.yaml": "a mounted credential of one region: a Job and a mount; the chart refuses any other delivery",
		"templates/bus-accounts.yaml":       "the accounts of the platform's own bus; an Organization's release has platformInstance: false, and the Blueprint's configSchema refuses true (TestPlatformBusAdmitted judges it)",
	},
}

// organizationCharts returns the charts of the tree that an Organization
// installs and that hold an ExternalSecret or a PushSecret: their folder by
// name, and those templates.
func organizationCharts(t *testing.T) (dirs map[string]string, templates map[string][]string) {
	t.Helper()
	src, err := os.ReadFile(organizationInstalls)
	if err != nil {
		t.Fatal(err)
	}
	installed := map[string]bool{}
	for _, m := range installRE.FindAllSubmatch(src, -1) {
		installed[string(m[1])] = true
	}
	if len(installed) == 0 {
		t.Fatalf("%s names no chart: the reader of this test no longer fits it", organizationInstalls)
	}
	dirs, templates = map[string]string{}, map[string][]string{}
	for _, layer := range []string{"platform", "products"} {
		charts, err := filepath.Glob(filepath.Join(repoRoot, layer, "*", "chart", "Chart.yaml"))
		if err != nil || len(charts) == 0 {
			t.Fatalf("no chart under %s: %v", layer, err)
		}
		for _, file := range charts {
			dir := filepath.Dir(file)
			meta, err := os.ReadFile(file) // #nosec G304 -- a file of this repository
			if err != nil {
				t.Fatal(err)
			}
			m := nameRE.FindSubmatch(meta)
			if m == nil {
				t.Fatalf("%s has no name", file)
			}
			name := string(m[1])
			blueprint, err := os.ReadFile(filepath.Join(filepath.Dir(dir), "blueprint.yaml")) // #nosec G304 -- a file of this repository
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if !installed[name] && !listedRE.Match(blueprint) {
				continue
			}
			files, err := filepath.Glob(filepath.Join(dir, "templates", "*.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				text, err := os.ReadFile(f) // #nosec G304 -- a file of this repository
				if err != nil {
					t.Fatal(err)
				}
				if secretObjRE.Match(text) {
					dirs[name] = dir
					templates[name] = append(templates[name], "templates/"+filepath.Base(f))
				}
			}
		}
	}
	return dirs, templates
}

// renderInOrganization renders a chart into the Organization's namespace and
// returns its ExternalSecrets and PushSecrets, by the template they come from.
func renderInOrganization(t *testing.T, chart string, values []string) map[string][]*unstructured.Unstructured {
	t.Helper()
	return renderStoreObjects(t, "blog", chart, organization, values)
}

// renderStoreObjects does so for a release in any namespace.
func renderStoreObjects(t *testing.T, name, chart, namespace string, values []string) map[string][]*unstructured.Unstructured {
	t.Helper()
	args := []string{"template", name, chart, "--namespace", namespace}
	for _, api := range []string{"external-secrets.io/v1", "external-secrets.io/v1alpha1", "postgresql.cnpg.io/v1", "cilium.io/v2", "cert-manager.io/v1"} {
		args = append(args, "--api-versions", api)
	}
	for _, v := range values {
		args = append(args, "--set", v)
	}
	cmd := exec.Command("helm", args...) // #nosec G204 -- fixed helm arguments of this test
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd.String(), err, stderr.String())
	}
	objs := map[string][]*unstructured.Unstructured{}
	source := ""
	for _, doc := range bytes.Split(out, []byte("\n---\n")) {
		if m := sourceRE.FindSubmatch(doc); m != nil {
			source = string(m[1])
		}
		if !bytes.Contains(doc, []byte("ExternalSecret")) && !bytes.Contains(doc, []byte("PushSecret")) {
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(doc), 4096).Decode(&obj.Object); err != nil && err != io.EOF {
			t.Fatalf("%s: %v", source, err)
		}
		if k := obj.GetKind(); k != "ExternalSecret" && k != "PushSecret" {
			continue
		}
		if obj.GetNamespace() == "" {
			obj.SetNamespace(namespace)
		}
		objs[source] = append(objs[source], obj)
	}
	return objs
}

// TestOrganizationChartsAdmitted evaluates what each of those charts renders.
func TestOrganizationChartsAdmitted(t *testing.T) {
	pol, _ := renderDefault(t)
	rule := compile(pol, true)
	if len(rule.errs) > 0 {
		t.Fatalf("the rendered policy does not compile: %v", rule.errs)
	}
	dirs, templates := organizationCharts(t)
	for name := range organizationValues {
		if dirs[name] == "" {
			t.Errorf("%s has values here and is no longer a chart of an Organization with an ExternalSecret or a PushSecret", name)
		}
	}
	for name, dir := range dirs {
		t.Run(name, func(t *testing.T) {
			if len(organizationValues[name]) == 0 {
				t.Fatalf("%s renders ExternalSecrets or PushSecrets (%v) in an Organization and has no values in organizationValues", name, templates[name])
			}
			build := exec.Command("sh", helmDep, "build", dir) // #nosec G204 -- a chart of this repository
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("sh %s build %s: %v\n%s", helmDep, dir, err, out)
			}
			reached := map[string]bool{}
			for _, values := range organizationValues[name] {
				for source, objs := range renderInOrganization(t, dir, values) {
					reached[source] = true
					for _, obj := range objs {
						d := decide(t, rule, obj)
						if d.Action != validating.ActionAdmit || d.Evaluation != validating.EvalAdmit {
							t.Errorf("%s: %s %s/%s is refused, so the install fails: %s", source, obj.GetKind(), obj.GetNamespace(), obj.GetName(), d.Message)
						}
					}
				}
			}
			for _, f := range templates[name] {
				if reason := notInOrganization[name][f]; !reached[f] && reason == "" {
					t.Errorf("no values of %s render an object of %s: it stays unjudged", name, f)
				} else if reached[f] && reason != "" {
					t.Errorf("%s of %s renders an object here, notInOrganization says it does not: %s", f, name, reason)
				}
			}
			for f := range notInOrganization[name] {
				if !slices.Contains(templates[name], f) {
					t.Errorf("notInOrganization names %s of %s, which holds no such object", f, name)
				}
			}
		})
	}
}

// TestPlatformBusAdmitted evaluates what bp-nats-jetstream renders as the
// platform's own bus, in the namespace of its kit slot: the login of the
// JetStream controller (SEC-664). Under another namespace's prefix the same
// object is refused, so the admission is the rule's.
func TestPlatformBusAdmitted(t *testing.T) {
	const from = "templates/bus-accounts.yaml"
	pol, _ := renderDefault(t)
	dir := repoRoot + "/platform/nats-jetstream/chart"
	if out, err := exec.Command("sh", helmDep, "build", dir).CombinedOutput(); err != nil { // #nosec G204 -- a chart of this repository
		t.Fatalf("sh %s build %s: %v\n%s", helmDep, dir, err, out)
	}
	objs := renderStoreObjects(t, "nats-jetstream", dir, "nats-system", nil)
	if len(objs[from]) == 0 {
		t.Fatalf("the platform's bus renders no ExternalSecret or PushSecret of %s; it renders %v", from, objs)
	}
	var cases, foreign []evalCase
	for source, list := range objs {
		for _, o := range list {
			name := source + ": " + o.GetKind() + " " + o.GetName()
			cases = append(cases, evalCase{name + " is admitted", o, true})
			moved := o.DeepCopy()
			moved.SetNamespace("catalyst")
			if data, _, _ := unstructured.NestedSlice(o.Object, "spec", "data"); len(data) > 0 {
				foreign = append(foreign, evalCase{name + " in another namespace is refused", moved, false})
			}
		}
	}
	if len(foreign) == 0 {
		t.Fatal("no object of the platform's bus names a key: the rule judges nothing of it")
	}
	for _, strict := range []bool{false, true} {
		check(t, compile(pol, strict), append(cases, foreign...), pol.Spec.Validations[0].Message)
	}
}

// TestPeerStoresBySelector: a chart that does not know the regions names the
// peer stores by their label. Exactly that selector is admitted; vault-region1
// does not carry the label (remote-key-scope-render.sh asserts it), and the key
// stays under the namespace's own prefix.
func TestPeerStoresBySelector(t *testing.T) {
	pol, _ := renderDefault(t)
	const own, foreign = "openova/apps/acme/oidc/wordpress", "openova/apps/other/oidc/wordpress"
	peers := func() map[string]any {
		return map[string]any{"matchLabels": map[string]any{storeScopeLabel: peerScope}}
	}
	push := func(key, name string, selector map[string]any) *unstructured.Unstructured {
		r := map[string]any{"kind": "ClusterSecretStore", "labelSelector": selector}
		if name != "" {
			r["name"] = name
		}
		return set(pushSecret(organization, key), []any{map[string]any{"kind": "SecretStore", "name": "openbao"}, r}, "secretStoreRefs")
	}
	// The ExternalSecret that delivers the login of the peer stores into the
	// namespace names no store: a generator mints its value.
	login := externalSecret(organization, nil)
	login.Object["spec"] = map[string]any{"dataFrom": []any{map[string]any{"sourceRef": map[string]any{
		"generatorRef": map[string]any{"apiVersion": "generators.external-secrets.io/v1alpha1", "kind": "ClusterGenerator", "name": "openbao-peer-push-token"}}}}}
	twoLabels := peers()
	twoLabels["matchLabels"].(map[string]any)["store"] = "openbao"
	withExpression := peers()
	withExpression["matchExpressions"] = []any{map[string]any{"key": "store", "operator": "Exists"}}
	for _, strict := range []bool{false, true} {
		c := compile(pol, strict)
		check(t, c, []evalCase{
			{"the login of the peer stores", login, true},
			{"the peer stores by their label, own key", push(own, "", peers()), true},
			{"the peer stores by their label, foreign key", push(foreign, "", peers()), false},
		}, pol.Spec.Validations[0].Message)
		check(t, c, []evalCase{
			{"another value of the label", push(own, "", map[string]any{"matchLabels": map[string]any{storeScopeLabel: "region1"}}), false},
			{"another label", push(own, "", map[string]any{"matchLabels": map[string]any{"store": peerScope}}), false},
			{"a second label", push(own, "", twoLabels), false},
			{"an expression beside the label", push(own, "", withExpression), false},
			{"an expression alone", push(own, "", map[string]any{"matchExpressions": withExpression["matchExpressions"]}), false},
			{"an empty selector", push(own, "", map[string]any{}), false},
			{"empty labels", push(own, "", map[string]any{"matchLabels": map[string]any{}}), false},
			{"a store name beside the label", push(own, "vault-region1", peers()), false},
		}, pol.Spec.Validations[1].Message)
	}
}
