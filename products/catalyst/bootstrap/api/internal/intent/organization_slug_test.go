package intent

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestOrganizationSampleReservedSlug checks the sample
// organization-sample-reserved-slug.yaml. Its one error is its slug, mgmt,
// which the not.enum list of spec.slug reserves: the schema refuses it on
// spec.slug, and accepts the same object with the slug acme-co.
func TestOrganizationSampleReservedSlug(t *testing.T) {
	obj := readSample(t, "organization-sample-reserved-slug.yaml")
	errs := Validate(obj)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), `"spec.slug" must not validate the schema (not)`) {
		t.Fatalf("the sample with the slug mgmt: want one error, the not rule of spec.slug, got %v", errs)
	}
	ok := obj.DeepCopy()
	if err := unstructured.SetNestedField(ok.Object, "acme-co", "spec", "slug"); err != nil {
		t.Fatal(err)
	}
	if errs := Validate(ok); len(errs) != 0 {
		t.Fatalf("the sample with the slug acme-co: %v", errs)
	}
}

// CTL-824: the label of an Organization's public names is one DNS label.
func TestOrganizationLabelIsOneDNSLabel(t *testing.T) {
	obj := readSample(t, "organization-sample-reserved-slug.yaml")
	for label, want := range map[string]bool{"acme": true, "": true, "acme-dev": true, "dev.acme": false, "acme.": false} {
		o := obj.DeepCopy()
		if err := unstructured.SetNestedField(o.Object, "acme-co", "spec", "slug"); err != nil {
			t.Fatal(err)
		}
		if err := unstructured.SetNestedField(o.Object, label, "spec", "tenantPublic", "subdomain"); err != nil {
			t.Fatal(err)
		}
		if errs := Validate(o); (len(errs) == 0) != want {
			t.Errorf("subdomain %q: accepted %v, want %v (%v)", label, len(errs) == 0, want, errs)
		}
	}
}

// TestOrganization_RefusesASignInRealmOfThePlatform: the definition of an
// Organization refuses the name of a sign-in realm the platform owns, and
// ReservedOrganizationSlug names it, one case per name.
func TestOrganization_RefusesASignInRealmOfThePlatform(t *testing.T) {
	for _, slug := range []string{"sovereign", "master", "catalyst", "openova"} {
		t.Run(slug, func(t *testing.T) {
			obj := readSample(t, "organization-sample-reserved-slug.yaml")
			if err := unstructured.SetNestedField(obj.Object, slug, "spec", "slug"); err != nil {
				t.Fatal(err)
			}
			errs := Validate(obj)
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), `"spec.slug" must not validate the schema (not)`) {
				t.Fatalf("want one error, the not rule of spec.slug, got %v", errs)
			}
			if !ReservedOrganizationSlug(slug) {
				t.Fatalf("ReservedOrganizationSlug(%q) = false", slug)
			}
		})
	}
}

// TestOrganizationSlugIsNoNameOfTheSnapshots: neither the namespace of the agent snapshots' store nor
// the folder that holds every Organization's snapshots in it is the name of an Organization.
func TestOrganizationSlugIsNoNameOfTheSnapshots(t *testing.T) {
	for _, slug := range []string{"ate-system", "atespaces"} {
		obj := readSample(t, "organization-sample-reserved-slug.yaml")
		if err := unstructured.SetNestedField(obj.Object, slug, "spec", "slug"); err != nil {
			t.Fatal(err)
		}
		if errs := Validate(obj); len(errs) != 1 || !strings.Contains(errs[0].Error(), `"spec.slug" must not validate the schema (not)`) {
			t.Errorf("the slug %s: want one error, the not rule of spec.slug, got %v", slug, errs)
		}
		if !ReservedOrganizationSlug(slug) {
			t.Errorf("ReservedOrganizationSlug(%q) = false", slug)
		}
	}
}

// TestReservedOrganizationSlug_TheRealmOfThisInstallation: the configured realm
// name is refused beside the list, and an ordinary name is not.
func TestReservedOrganizationSlug_TheRealmOfThisInstallation(t *testing.T) {
	t.Setenv("CATALYST_KC_REALM", "north")
	for slug, want := range map[string]bool{"north": true, "sovereign": true, "mgmt": true, "acme-co": false, "": false} {
		if got := ReservedOrganizationSlug(slug); got != want {
			t.Errorf("ReservedOrganizationSlug(%q) = %v, want %v", slug, got, want)
		}
	}
}

// TestThePlatformsOwnRealmsAreNoOrganizationsName: an Organization's slug names
// its sign-in realm and its Gitea Org. The realms sovereign and master and the
// platform's Gitea Orgs are refused by the schema and by
// ReservedOrganizationSlug, and an ordinary name by neither.
func TestThePlatformsOwnRealmsAreNoOrganizationsName(t *testing.T) {
	obj := readSample(t, "organization-sample-reserved-slug.yaml")
	for slug, want := range map[string]bool{
		"sovereign": true, "master": true, "openova": true, "catalog-sovereign": true,
		"catalyst-policy-exceptions": true, "gateway-system": true, "knative-serving": true, "kube-node-lease": true,
		"kube-public": true, "local-path-storage": true, "openova-system": true, "vcluster-system": true,
		"acme-co": false, "sovereign-bank": false, "masters": false,
	} {
		if err := unstructured.SetNestedField(obj.Object, slug, "spec", "slug"); err != nil {
			t.Fatal(err)
		}
		if refused := len(Validate(obj)) != 0; refused != want {
			t.Errorf("slug %s: the schema refuses it: %v, want %v", slug, refused, want)
		}
		if got := ReservedOrganizationSlug(slug); got != want {
			t.Errorf("ReservedOrganizationSlug(%s) = %v; want %v", slug, got, want)
		}
	}
}

// TestOrganizationSlugIsNoGroupOfARealm: an Organization cannot take the name of a group that a
// realm of the platform uses for its own people.
func TestOrganizationSlugIsNoGroupOfARealm(t *testing.T) {
	for _, slug := range []string{"sovereign-admins", "sovereign-ops", "sovereign-viewers", "org-admins", "org-ops", "org-viewers"} {
		obj := readSample(t, "organization-sample-reserved-slug.yaml")
		if err := unstructured.SetNestedField(obj.Object, slug, "spec", "slug"); err != nil {
			t.Fatal(err)
		}
		if errs := Validate(obj); len(errs) != 1 || !strings.Contains(errs[0].Error(), `"spec.slug" must not validate the schema (not)`) {
			t.Errorf("the slug %s: want one error, the not rule of spec.slug, got %v", slug, errs)
		}
	}
}
