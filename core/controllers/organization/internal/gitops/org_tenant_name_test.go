package gitops

import (
	"testing"

	"sigs.k8s.io/yaml"
)

// An Organization's name and its first owner's address reach the values of its
// own Keycloak release exactly as typed.
func TestOrgTenantHandsTheNameOnAsTyped(t *testing.T) {
	for _, name := range []string{"Acme $(x) $$ ${y}", `Müller "Bau" \ Söhne: #1`, "{{ .Slug }}"} {
		in := orgTenantParityInputs(kitKeycloakPin(t))["free"]
		in.OrgTenant.CompanyName = name
		in.OrgTenant.AdminEmail = name + "@acme.example"
		files, err := Render(in)
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		var hr struct {
			Spec struct {
				Values struct {
					RealmConfig struct {
						Tenant struct {
							DisplayName string `json:"displayName"`
							AdminEmail  string `json:"adminEmail"`
						} `json:"tenant"`
					} `json:"realmConfig"`
				} `json:"values"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(files[SharedHostAppsDir+"/"+OrgTenantKeycloakDoc], &hr); err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		if got := hr.Spec.Values.RealmConfig.Tenant; got.DisplayName != name || got.AdminEmail != name+"@acme.example" {
			t.Errorf("name %q reached the release as %+v", name, got)
		}
	}
}
