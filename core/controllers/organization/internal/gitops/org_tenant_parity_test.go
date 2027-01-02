package gitops

// CTL-208 — the controller renders what the org-tenants overlay rendered. The
// overlay's own render of two fixture Organizations is kept under
// testdata/org-tenant-overlay/ (catalyst-api's
// TestOrgTenantOverlayMatchesParityGolden holds it to the overlay's code);
// this test renders the same two Organizations here and compares them object
// by object: the overlay's commonLabels are put on its objects first, as
// kustomize put them, and then every field of every object must be equal, so
// no name, namespace, label or spec change can re-create a stateful object.

import (
	"embed"
	"fmt"
	"path"
	"reflect"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const orgTenantGoldenDir = "testdata/org-tenant-overlay"

//go:embed testdata/org-tenant-overlay
var orgTenantGolden embed.FS

// orgTenantParityInputs are the controller-side inputs of the two fixtures of
// the golden, frozen as catalyst-api's last overlay render before CTL-208
// removed it (same Organization, same relay smtp.relay.alpha.example.org:2525).
// The one deliberate difference is the chart version: the overlay floated on
// "*", the controller pins the bootstrap kit's bp-keycloak version (pin).
func orgTenantParityInputs(pin string) map[string]Inputs {
	base := func(slug string, t OrgTenantInputs) Inputs {
		in := liveShapedInputs()
		in.Slug = slug
		in.SovereignFQDN = "t07.omani.works"
		in.HostCluster = "t07.omani.works"
		t.RealmSMTPHost = "smtp.relay.alpha.example.org"
		t.RealmSMTPPort = "2525"
		t.KeycloakChartVersion = pin
		in.OrgTenant = &t
		return in
	}
	return map[string]Inputs{
		"free": base("acme", OrgTenantInputs{
			TenantID:     "org-7f3a",
			ParentDomain: "omani.homes",
			AdminEmail:   "owner@acme.example",
			CompanyName:  "Acme Trading",
		}),
		"byo": base("beta", OrgTenantInputs{
			TenantID:     "org-9c21",
			ParentDomain: "omani.homes",
			OwnDomain:    "beta.example",
			AdminEmail:   "owner@beta.example",
			CompanyName:  "Beta Logistics",
		}),
	}
}

// parityObjects splits a multi-document YAML into objects keyed by
// kind/namespace/name.
func parityObjects(t *testing.T, where string, doc []byte) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, part := range strings.Split("\n"+string(doc), "\n---") {
		if strings.TrimSpace(stripYAMLComments(part)) == "" {
			continue
		}
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(part), &obj); err != nil {
			t.Fatalf("%s: parse: %v", where, err)
		}
		md, _ := obj["metadata"].(map[string]any)
		key := fmt.Sprintf("%v/%v/%v", obj["kind"], md["namespace"], md["name"])
		if _, dup := out[key]; dup {
			t.Fatalf("%s: %s twice", where, key)
		}
		out[key] = obj
	}
	return out
}

func stripYAMLComments(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

func TestOrgTenantRenderMatchesOverlayObjectByObject(t *testing.T) {
	pin := kitKeycloakPin(t)
	for name, in := range orgTenantParityInputs(pin) {
		kustom, err := orgTenantGolden.ReadFile(path.Join(orgTenantGoldenDir, name, "kustomization.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var k struct {
			CommonLabels map[string]string `json:"commonLabels"`
		}
		if err := yaml.Unmarshal(kustom, &k); err != nil {
			t.Fatal(err)
		}
		if len(k.CommonLabels) == 0 {
			t.Fatalf("%s: the overlay golden carries no commonLabels", name)
		}
		files, err := Render(in)
		if err != nil {
			t.Fatalf("%s: render: %v", name, err)
		}
		for _, doc := range []string{OrgTenantKeycloakDoc, OrgTenantCertificateDoc} {
			raw, err := orgTenantGolden.ReadFile(path.Join(orgTenantGoldenDir, name, doc))
			if err != nil {
				t.Fatal(err)
			}
			want := parityObjects(t, name+"/overlay/"+doc, raw)
			for _, obj := range want {
				md := obj["metadata"].(map[string]any)
				labels, _ := md["labels"].(map[string]any)
				if labels == nil {
					labels = map[string]any{}
				}
				for lk, lv := range k.CommonLabels {
					labels[lk] = lv
				}
				md["labels"] = labels
				if obj["kind"] == "HelmRelease" {
					pinGoldenChartVersion(t, name, obj, pin)
					// The third deliberate difference (SEC-330): the release
					// carries the store's listener stage of the Sovereign,
					// here tls, the stage of the default address.
					spec, _ := obj["spec"].(map[string]any)
					values, _ := spec["values"].(map[string]any)
					if values == nil {
						t.Fatalf("%s: the overlay golden's release has no spec.values", name)
					}
					values["global"] = map[string]any{"openbaoListenerStage": "tls"}
					// The fourth (ACC-669): a release that failed is tried again.
					for _, step := range []string{"install", "upgrade"} {
						spec[step].(map[string]any)["strategy"] = map[string]any{"name": "RetryOnFailure", "retryInterval": "5m"}
					}
				}
				// The second deliberate difference: the two stateful objects
				// are never pruned (a rollback of the hand-over cannot delete
				// them); the cert-strategy ConfigMap holds nothing and stays
				// prunable.
				if obj["kind"] == "HelmRelease" || obj["kind"] == "Certificate" {
					md["annotations"] = map[string]any{PruneAnnotation: PruneDisabled}
				}
			}
			got := parityObjects(t, name+"/controller/"+doc, files[SharedHostAppsDir+"/"+doc])
			keys := map[string]bool{}
			for key := range want {
				keys[key] = true
			}
			for key := range got {
				keys[key] = true
			}
			var sorted []string
			for key := range keys {
				sorted = append(sorted, key)
			}
			sort.Strings(sorted)
			for _, key := range sorted {
				w, inWant := want[key]
				g, inGot := got[key]
				switch {
				case !inGot:
					t.Errorf("%s/%s: the overlay renders %s and the controller does not", name, doc, key)
				case !inWant:
					t.Errorf("%s/%s: the controller renders %s and the overlay did not", name, doc, key)
				case !reflect.DeepEqual(w, g):
					wy, _ := yaml.Marshal(w)
					gy, _ := yaml.Marshal(g)
					t.Errorf("%s/%s: %s differs\n--- overlay\n%s\n--- controller\n%s", name, doc, key, wy, gy)
				}
			}
		}
		index := string(files[SharedHostAppsDir+"/kustomization.yaml"])
		for _, doc := range []string{OrgTenantKeycloakDoc, OrgTenantCertificateDoc} {
			if !strings.Contains(index, "- "+doc) {
				t.Errorf("%s: the home host-apps index does not list %s:\n%s", name, doc, index)
			}
		}
	}
}

// Exactly the Keycloak release and the own-domain Certificate carry the prune
// guard, under the names the Organization's deletion removes them by.
func TestOrgTenantStatefulObjectsArePruneDisabled(t *testing.T) {
	for name, in := range orgTenantParityInputs(kitKeycloakPin(t)) {
		files, err := Render(in)
		if err != nil {
			t.Fatal(err)
		}
		guarded := map[string]bool{}
		for _, doc := range []string{OrgTenantKeycloakDoc, OrgTenantCertificateDoc} {
			for key, obj := range parityObjects(t, name+"/"+doc, files[SharedHostAppsDir+"/"+doc]) {
				md := obj["metadata"].(map[string]any)
				ann, _ := md["annotations"].(map[string]any)
				if ann[PruneAnnotation] == PruneDisabled {
					guarded[key] = true
				}
			}
		}
		want := map[string]bool{"HelmRelease/" + in.Slug + "/" + OrgTenantKeycloakRelease: true}
		if in.OrgTenant.OwnDomain != "" {
			want["Certificate/"+in.Slug+"/"+OrgTenantCertificateName(in.Slug)] = true
		}
		if !reflect.DeepEqual(guarded, want) {
			t.Errorf("%s: prune-disabled objects %v, want %v", name, guarded, want)
		}
	}
}

// A Organization the funnel did not make renders neither document.
func TestOrgTenantRenderAbsentWithoutTenant(t *testing.T) {
	files, err := Render(liveShapedInputs())
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range []string{OrgTenantKeycloakDoc, OrgTenantCertificateDoc} {
		if _, ok := files[SharedHostAppsDir+"/"+doc]; ok {
			t.Errorf("an Organization without tenant inputs renders %s", doc)
		}
	}
}

// An Organization that waits for its turn keeps the release that Git holds: the
// render leaves the document out (the commit never removes one) and keeps the
// Certificate. The form is the same for every Organization and changes with the
// chart.
func TestAWaitingOrganizationKeepsItsSignIn(t *testing.T) {
	forms := map[string]bool{}
	for name, in := range orgTenantParityInputs(kitKeycloakPin(t)) {
		tenant := *in.OrgTenant
		tenant.Form = OrgSignInForm(tenant, "tls")
		forms[tenant.Form] = true
		in.OrgTenant = &tenant
		files, err := Render(in)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(files[SharedHostAppsDir+"/"+OrgTenantKeycloakDoc]), OrgSignInFormAnnotation+": \""+tenant.Form+"\"") {
			t.Errorf("%s: the release does not carry its form", name)
		}
		tenant.KeepSignIn = true
		if files, err = Render(in); err != nil {
			t.Fatal(err)
		}
		index := string(files[SharedHostAppsDir+"/kustomization.yaml"])
		if _, ok := files[SharedHostAppsDir+"/"+OrgTenantKeycloakDoc]; ok || strings.Contains(index, OrgTenantKeycloakDoc) {
			t.Errorf("%s: an Organization that waits gets a new release", name)
		}
		if _, ok := files[SharedHostAppsDir+"/"+OrgTenantCertificateDoc]; !ok || !strings.Contains(index, OrgTenantCertificateDoc) {
			t.Errorf("%s: an Organization that waits loses its certificate", name)
		}
		tenant.KeycloakChartVersion = "99.0.0"
		if OrgSignInForm(tenant, "tls") == tenant.Form {
			t.Errorf("%s: another chart is the same form", name)
		}
	}
	if len(forms) != 1 {
		t.Errorf("the forms of the Organizations differ: %v", forms)
	}
}
