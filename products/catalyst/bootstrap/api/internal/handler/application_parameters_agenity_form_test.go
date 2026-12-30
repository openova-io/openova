// The order form of the agent workspace (spec.configSchema of
// products/agenity/blueprint.yaml) against the parameters the install doors
// write. The API and the application-controller judge the whole
// spec.parameters with it, a person's values and the platform's together, so a
// form that refuses one of the platform's stops every installation.
package handler

import (
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

func agenityOrderForm(t *testing.T) map[string]interface{} {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRootFor5389Tokens(t), "products", "agenity", "blueprint.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var card map[string]interface{}
	if err := yaml.Unmarshal(raw, &card); err != nil {
		t.Fatal(err)
	}
	form, _, err := unstructured.NestedMap(card, "spec", "configSchema")
	if err != nil || len(form) == 0 {
		t.Fatalf("the card has no spec.configSchema (%v): every value would pass", err)
	}
	return form
}

// formDefaults returns what the form fills in when a person changes nothing.
func formDefaults(schema map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	props, _, _ := unstructured.NestedMap(schema, "properties")
	for name, p := range props {
		prop, _ := p.(map[string]interface{})
		if d, ok := prop["default"]; ok {
			out[name] = d
		} else if sub := formDefaults(prop); len(sub) > 0 {
			out[name] = sub
		}
	}
	return out
}

// agenityWrittenParameters returns spec.parameters as each door writes them,
// made by the doors' own functions.
func agenityWrittenParameters(t *testing.T) map[string]map[string]interface{} {
	t.Helper()
	const sovereign, consoleHost = "example.com", "console.acme.homes.example"
	files, err := renderOrganizationOverlay(store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "owner@acme.example",
		OTECHFQDN:       sovereign,
		ParentDomain:    "homes.example",
		TenantNamespace: "org-t-acme",
	}, OrganizationChartVersions{})
	if err != nil {
		t.Fatal(err)
	}
	initial, err := funnelApplicationsFromOverlay(files)
	if err != nil {
		t.Fatal(err)
	}
	seeded := func(values map[string]interface{}) *unstructured.Unstructured {
		body := instances.CreateInstanceRequest{Blueprint: "bp-agenity", Org: "acme", Name: "agenity", Values: values}
		body.Sanitise()
		seed, err := body.Build("singleton")
		if err != nil {
			t.Fatal(err)
		}
		seed.SovereignFQDN, seed.OrgConsoleHost = sovereign, consoleHost
		return newApplicationCRFromSeed(seed)
	}
	apps := map[string]*unstructured.Unstructured{
		"the console's new instance": seeded(nil),
		"the Application route": newApplicationUnstructured(applicationInstallRequest{
			Name:            "agenity",
			OrganizationRef: "acme",
			EnvironmentRef:  "acme-prod",
			BlueprintRef:    applicationBlueprintRef{Name: "bp-agenity", Version: "0.5.45"},
		}, sovereign, consoleHost),
	}
	for _, app := range initial {
		if app.Blueprint == "bp-agenity" {
			apps["the first installation of an Organization"] = seeded(app.Parameters)
		}
	}
	if len(apps) != 3 {
		t.Fatal("the initial Applications have no bp-agenity")
	}
	out := map[string]map[string]interface{}{}
	for door, app := range apps {
		params, _, err := unstructured.NestedMap(app.Object, "spec", "parameters")
		if err != nil {
			t.Fatalf("%s: %v", door, err)
		}
		for _, path := range [][]string{{"sovereignFqdn"}, {"httpRoute", "hostnames"}, {"openovaMCP", "tenantHost"}} {
			if _, ok, _ := unstructured.NestedFieldNoCopy(params, path...); !ok {
				t.Fatalf("%s writes no %v: this test has nothing to judge", door, path)
			}
		}
		if _, ok, _ := unstructured.NestedFieldNoCopy(params, "oidcGate", "allowedGroups"); !ok {
			if err := unstructured.SetNestedStringSlice(params, []string{"acme"}, "oidcGate", "allowedGroups"); err != nil {
				t.Fatalf("%s: %v", door, err)
			}
		}
		out[door] = params
	}
	return out
}

func TestAgenityOrderForm_AcceptsWhatThePlatformWrites(t *testing.T) {
	form := agenityOrderForm(t)
	accepted := agenityWrittenParameters(t)
	accepted["nothing"] = map[string]interface{}{}
	accepted["the form's own defaults"] = formDefaults(form)
	// Keys of releases before 0.5.44. No door writes them any more; a workspace
	// installed then still has them stored.
	accepted["a workspace of an older release"] = map[string]interface{}{
		"sovereignFqdn": "acme.homes.example",
		"anthropic":     map[string]interface{}{"externalSecret": map[string]interface{}{"enabled": true}},
		"openovaMCP": map[string]interface{}{
			"tenantHost":        "console.acme.homes.example",
			"bearerSecret":      map[string]interface{}{"name": "agenity-mcp-bearer", "key": "bearer"},
			"rs256PubkeySecret": map[string]interface{}{"name": "agenity-mcp-bearer", "key": "pubkeyPem"},
			"mcpBearer":         map[string]interface{}{"externalSecret": map[string]interface{}{"enabled": true}},
		},
	}
	if len(accepted["the form's own defaults"]) == 0 {
		t.Fatal("the form has no default")
	}
	for name, params := range accepted {
		for _, person := range []bool{false, true} {
			if person { // what Save under Settings sends: the stored values and a person's
				params = (&unstructured.Unstructured{Object: params}).DeepCopy().Object
				if err := unstructured.SetNestedStringSlice(params, []string{"git.example.com", "*.example.org"}, "networkPolicy", "egress", "extraHosts"); err != nil {
					t.Fatal(err)
				}
			}
			rep, err := validate.Parameters(form, params)
			if err != nil {
				t.Fatal(err)
			}
			if !rep.Valid {
				t.Errorf("%s (with a person's own hosts: %v) is refused: %v\n%v", name, person, rep.Errors, params)
			}
		}
	}
}

func TestAgenityOrderForm_RefusesAWrongTypeInADescribedField(t *testing.T) {
	form := agenityOrderForm(t)
	for name, raw := range map[string]string{
		"networkPolicy as a switch": `{"networkPolicy":true}`,
		"egress as a list":          `{"networkPolicy":{"egress":["git.example.com"]}}`,
		"the hosts as one text":     `{"networkPolicy":{"egress":{"extraHosts":"git.example.com"}}}`,
		"a host as a number":        `{"networkPolicy":{"egress":{"extraHosts":[443]}}}`,
		"an address with a scheme":  `{"networkPolicy":{"egress":{"extraHosts":["https://git.example.com"]}}}`,
	} {
		for door, params := range agenityWrittenParameters(t) {
			var wrong map[string]interface{}
			if err := yaml.Unmarshal([]byte(raw), &wrong); err != nil {
				t.Fatal(err)
			}
			for k, v := range wrong {
				params[k] = v
			}
			rep, err := validate.Parameters(form, params)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Valid {
				t.Errorf("%s beside what %s writes is accepted", name, door)
			}
		}
	}
}

// Agents in Pods of their own need the platform's admission rule for these
// Pods. Until it is there nobody of an Organization turns them on (ADR-0051):
// neither the route nor the application-controller takes a value for them.
func TestAgenityOrderForm_KeepsAgentPodsClosed(t *testing.T) {
	form := agenityOrderForm(t)
	for name, c := range map[string]struct {
		raw   string
		valid bool
	}{
		"what the console sends for an object without a field": {`{}`, true},
		"the switch":                  {`{"enabled":true}`, false},
		"the switch as a text":        {`{"enabled":"true"}`, false},
		"the switch, with an image":   {`{"enabled":true,"image":{"tag":"v0.18.1"}}`, false},
		"an image without the switch": {`{"image":{"repository":"registry.example.com/any/image"}}`, false},
		"no object":                   {`true`, false},
	} {
		for door, params := range agenityWrittenParameters(t) {
			var value interface{}
			if err := yaml.Unmarshal([]byte(c.raw), &value); err != nil {
				t.Fatal(err)
			}
			params["agentPods"] = value
			params["image"] = map[string]interface{}{"repository": "registry.example.com/any/image", "tag": "1"}
			rep, err := validate.Parameters(form, params)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Valid != c.valid {
				t.Errorf("agentPods: %s, beside what %s writes: valid=%v, want %v (%v)", name, door, rep.Valid, c.valid, rep.Errors)
			}
		}
	}
}
