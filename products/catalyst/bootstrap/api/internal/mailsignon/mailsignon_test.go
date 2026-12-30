// mailsignon_test.go — the mail Application of a new
// Organization reads its sign-on client secret from the Secret the
// per-Organization Keycloak writes, and asks for nothing that has no writer.
//
// # What went wrong
//
// The funnel's bp-stalwart-tenant values turned on the chart's
// keycloak.oidcExternalSecret and pointed it at the OpenBao key
// sovereign/<fqdn>/stalwart/<tenant>/oidc. Nothing writes that key. The
// ExternalSecret stayed not ready, the helm-controller waits on every object
// of a release, and so the mail Application of EVERY new Organization ended
// failed after its install timeout and retries.
//
// # Who writes the secret
//
// The per-Organization Keycloak (bp-keycloak, realmConfig.tenant, rendered by
// the Organization controller into the Organization namespace) generates the
// secret of client "stalwart", imports it into realm org-<slug> and writes the
// same bytes into the Secret named by realmConfig.tenant.stalwart.clientSecretName
// in that namespace (platform/keycloak/chart/templates/configmap-tenant-realm.yaml).
// The mail Application is installed into the same namespace, so it reads that
// Secret as it is: no ExternalSecret, and no second copy rendered by the mail
// chart (its oidcAutoProvision fallback would put the same Secret name under a
// second Helm release, which Helm refuses as an ownership conflict).
//
// The test reads the Application parameters as the funnel hands them to the
// console's create function: spec.values of the document the production
// renderer (handler.DefaultOrganizationGitOpsWriter) gives for the mail chart.
// It reads the Secret name from the Keycloak chart's own values, so a rename
// on either side fails here.
package mailsignon_test

import (
	"os"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// keycloakChartValues is the values file of the Keycloak chart, from this
// package's directory (where go test runs the tests of the package).
const keycloakChartValues = "../../../../../../platform/keycloak/chart/values.yaml"

// keycloakStalwartSecretName returns realmConfig.tenant.stalwart.clientSecretName
// from the Keycloak chart: the Secret the per-Organization Keycloak writes.
// The Organization controller sets no stalwart block of its own on bp-keycloak,
// so the chart default is the name written on a live Organization.
func keycloakStalwartSecretName(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(keycloakChartValues)
	if err != nil {
		t.Fatalf("read %s: %v", keycloakChartValues, err)
	}
	var v struct {
		RealmConfig struct {
			Tenant struct {
				Stalwart struct {
					ClientSecretName string `yaml:"clientSecretName"`
				} `yaml:"stalwart"`
			} `yaml:"tenant"`
		} `yaml:"realmConfig"`
	}
	if err := yaml.Unmarshal(raw, &v); err != nil {
		t.Fatalf("parse %s: %v", keycloakChartValues, err)
	}
	name := v.RealmConfig.Tenant.Stalwart.ClientSecretName
	if name == "" {
		t.Fatalf("%s: realmConfig.tenant.stalwart.clientSecretName is empty", keycloakChartValues)
	}
	return name
}

// stalwartFunnelParameters returns the parameters the funnel installs the
// mail Application with.
func stalwartFunnelParameters(t *testing.T) map[string]interface{} {
	t.Helper()
	rec := store.OrganizationProvisionRecord{
		OrganizationID:  "t-acme",
		Subdomain:       "acme",
		DomainMode:      store.OrganizationDomainFreeSubdomain,
		AdminEmail:      "admin@acme.test",
		CompanyName:     "Acme Corp",
		OTECHFQDN:       "sovereign.example.test",
		VClusterName:    "vc-acme",
		TenantNamespace: "acme",
	}
	files, err := handler.DefaultOrganizationGitOpsWriter{ImageRegistry: func(configured string) (upstream.ImageRegistry, error) {
		return upstream.ImageRegistryOf(nil, configured)
	}}.RenderTenantOverlay(rec)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for name, body := range files {
		var hr struct {
			Spec struct {
				Chart struct {
					Spec struct {
						Chart string `yaml:"chart"`
					} `yaml:"spec"`
				} `yaml:"chart"`
				Values map[string]interface{} `yaml:"values"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(body), &hr); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		if hr.Spec.Chart.Spec.Chart == "bp-stalwart-tenant" {
			return hr.Spec.Values
		}
	}
	t.Fatalf("the funnel installs no bp-stalwart-tenant Application (got %d files)", len(files))
	return nil
}

// stalwartParamMap returns m[key] as a map, failing the test when it is absent.
func stalwartParamMap(t *testing.T, m map[string]interface{}, path, key string) map[string]interface{} {
	t.Helper()
	c, ok := m[key].(map[string]interface{})
	if !ok {
		t.Fatalf("%s.%s is not stated in the mail Application parameters (got %#v)", path, key, m[key])
	}
	return c
}

func TestFunnelStalwartTakesItsOIDCSecretFromThePerOrgKeycloak(t *testing.T) {
	params := stalwartFunnelParameters(t)
	kc := stalwartParamMap(t, params, "values", "keycloak")

	// The Secret the per-Organization Keycloak writes.
	if want, got := keycloakStalwartSecretName(t), kc["clientSecretName"]; got != want {
		t.Errorf("keycloak.clientSecretName = %#v, want %q: the name the per-Organization Keycloak writes the client secret under", got, want)
	}

	// No ExternalSecret: the chart default is enabled, so the parameters must
	// say false, and must name no store key (nothing writes one).
	es := stalwartParamMap(t, kc, "values.keycloak", "oidcExternalSecret")
	if enabled, ok := es["enabled"].(bool); !ok || enabled {
		t.Errorf("keycloak.oidcExternalSecret.enabled = %#v, want false: the ExternalSecret reads an OpenBao key nothing writes and holds the release not ready", es["enabled"])
	}
	if ref, has := es["remoteRef"]; has {
		t.Errorf("keycloak.oidcExternalSecret.remoteRef = %#v, want absent: no component writes that key", ref)
	}

	// No second owner of the Secret: the chart default renders its own
	// generated copy under the same name, which belongs to bp-keycloak.
	ap := stalwartParamMap(t, kc, "values.keycloak", "oidcAutoProvision")
	if enabled, ok := ap["enabled"].(bool); !ok || enabled {
		t.Errorf("keycloak.oidcAutoProvision.enabled = %#v, want false: the Secret is written by the per-Organization Keycloak; a copy from the mail chart is a second Helm owner and a secret the realm does not know", ap["enabled"])
	}
}
