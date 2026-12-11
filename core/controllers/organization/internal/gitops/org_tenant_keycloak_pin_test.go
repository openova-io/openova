package gitops

// CTL-208 — an Organization's own Keycloak runs the bp-keycloak version the
// bootstrap kit pins. The kit's HelmRelease flux-system/bp-keycloak is the ONE
// source: the controller reads its version (controller/org_tenant.go
// keycloakChartVersion); the chart's controllers.organization.keycloakChartVersion
// is an override only and empty by default. These tests hold that default to
// empty (a second copy could differ silently), hold the rendered HelmRelease
// to the kit's pin, and hold the refusal of an empty value or a range (the
// overlay floated on "*").

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// kitKeycloakPin is spec.chart.spec.version of the bootstrap kit's bp-keycloak
// HelmRelease. Both files read here are in pinnedSources, so a change to
// either runs these tests.
func kitKeycloakPin(t *testing.T) string {
	t.Helper()
	raw := readRepo(t, "clusters/_template/bootstrap-kit/09-keycloak.yaml")
	pin := ""
	for _, part := range strings.Split("\n"+raw, "\n---") {
		var obj struct {
			Kind string `json:"kind"`
			Spec struct {
				Chart struct {
					Spec struct {
						Chart   string `json:"chart"`
						Version string `json:"version"`
					} `json:"spec"`
				} `json:"chart"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal([]byte(part), &obj); err != nil {
			t.Fatalf("09-keycloak.yaml: %v", err)
		}
		if obj.Kind == "HelmRelease" && obj.Spec.Chart.Spec.Chart == "bp-keycloak" {
			if pin != "" {
				t.Fatal("09-keycloak.yaml: two bp-keycloak HelmReleases")
			}
			pin = obj.Spec.Chart.Spec.Version
		}
	}
	if !exactChartVersionRE.MatchString(pin) {
		t.Fatalf("09-keycloak.yaml: the bp-keycloak pin is %q, not an exact version", pin)
	}
	return pin
}

// pinGoldenChartVersion turns the overlay golden's floating "*" into the pin,
// the one field the controller deliberately renders otherwise.
func pinGoldenChartVersion(t *testing.T, name string, hr map[string]any, pin string) {
	t.Helper()
	spec, _ := hr["spec"].(map[string]any)
	chart, _ := spec["chart"].(map[string]any)
	cs, _ := chart["spec"].(map[string]any)
	if cs == nil || cs["version"] != "*" {
		t.Fatalf("%s: the overlay golden's HelmRelease chart version is not \"*\": %v", name, cs)
	}
	cs["version"] = pin
}

// controllerKeycloakDoc is the Organization's own Keycloak HelmRelease as this
// controller renders it for a funnel Organization (CTL-208 moved it here from
// the BSS door's orgTenantTemplates); the quota pins read its values.
func controllerKeycloakDoc(t *testing.T) string {
	t.Helper()
	files, err := Render(orgTenantParityInputs(kitKeycloakPin(t))["free"])
	if err != nil {
		t.Fatal(err)
	}
	doc, ok := files[SharedHostAppsDir+"/"+OrgTenantKeycloakDoc]
	if !ok || len(doc) == 0 {
		t.Fatalf("vacuity: no %s rendered for a funnel Organization", OrgTenantKeycloakDoc)
	}
	return string(doc)
}

func renderedKeycloakVersion(t *testing.T, files map[string][]byte) string {
	t.Helper()
	var hr struct {
		Kind string `json:"kind"`
		Spec struct {
			Chart struct {
				Spec struct {
					Version string `json:"version"`
				} `json:"spec"`
			} `json:"chart"`
		} `json:"spec"`
	}
	raw, ok := files[SharedHostAppsDir+"/"+OrgTenantKeycloakDoc]
	if !ok {
		t.Fatalf("no %s rendered", OrgTenantKeycloakDoc)
	}
	if err := yaml.Unmarshal(raw, &hr); err != nil {
		t.Fatal(err)
	}
	if hr.Kind != "HelmRelease" {
		t.Fatalf("%s is a %q", OrgTenantKeycloakDoc, hr.Kind)
	}
	return hr.Spec.Chart.Spec.Version
}

// The chart's override is empty by default, so the kit's HelmRelease is the
// one source; the controller's HelmRelease carries the kit's pin.
func TestOrgKeycloakVersionHasOneSource(t *testing.T) {
	pin := kitKeycloakPin(t)
	raw := readRepo(t, "products/catalyst/chart/values.yaml")
	var values struct {
		Controllers struct {
			Organization struct {
				KeycloakChartVersion *string `json:"keycloakChartVersion"`
			} `json:"organization"`
		} `json:"controllers"`
	}
	if err := yaml.Unmarshal([]byte(raw), &values); err != nil {
		t.Fatal(err)
	}
	got := values.Controllers.Organization.KeycloakChartVersion
	if got == nil {
		t.Fatal("vacuity: products/catalyst/chart/values.yaml has no controllers.organization.keycloakChartVersion key")
	}
	if *got != "" {
		t.Fatalf("products/catalyst/chart/values.yaml controllers.organization.keycloakChartVersion is %q: a second copy of the version that can differ from the kit's pin %q silently; leave it empty (the controller reads the kit's HelmRelease flux-system/bp-keycloak)", *got, pin)
	}
	for name, in := range orgTenantParityInputs(pin) {
		files, err := Render(in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := renderedKeycloakVersion(t, files); got != pin {
			t.Errorf("%s: the Organization's Keycloak HelmRelease carries version %q, the kit pins %q", name, got, pin)
		}
	}
}

// No value, "*" or a range is refused with the name of the setting.
func TestOrgTenantRefusesAKeycloakVersionThatIsNotExact(t *testing.T) {
	for _, v := range []string{"", "*", ">=1.5.0", "1.5.x", "~1.5"} {
		in := orgTenantParityInputs(v)["free"]
		_, err := Render(in)
		if err == nil {
			t.Errorf("version %q: rendered", v)
			continue
		}
		if !strings.Contains(err.Error(), "CATALYST_ORG_BP_KEYCLOAK_VER") {
			t.Errorf("version %q: the error does not name the setting: %v", v, err)
		}
	}
}
