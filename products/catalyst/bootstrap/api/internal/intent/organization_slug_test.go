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
		if got, err := ReservedOrganizationSlug(slug); err != nil || got != want {
			t.Errorf("ReservedOrganizationSlug(%s) = %v, %v; want %v", slug, got, err, want)
		}
	}
}
