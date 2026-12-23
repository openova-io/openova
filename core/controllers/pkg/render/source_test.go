package render

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// acceptedSourceKinds reads the enum of spec.manifests.source.kind of every
// served version from the Blueprint CRD itself, so a word added to the schema
// reaches the test below without anybody remembering it.
func acceptedSourceKinds(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "products/catalyst/chart/crds/blueprint.yaml"))
	if err != nil {
		t.Fatalf("read the Blueprint CRD: %v", err)
	}
	var crd map[string]interface{}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatalf("parse the Blueprint CRD: %v", err)
	}
	versions, _, err := unstructured.NestedSlice(crd, "spec", "versions")
	if err != nil {
		t.Fatalf("spec.versions: %v", err)
	}
	var kinds []string
	for _, v := range versions {
		version, ok := v.(map[string]interface{})
		if !ok {
			t.Fatalf("a version of the Blueprint CRD is %T", v)
		}
		enum, _, err := unstructured.NestedStringSlice(version, "schema", "openAPIV3Schema",
			"properties", "spec", "properties", "manifests", "properties", "source", "properties", "kind", "enum")
		if err != nil {
			t.Fatalf("source.kind enum: %v", err)
		}
		kinds = append(kinds, enum...)
	}
	if len(kinds) == 0 {
		t.Fatal("the Blueprint CRD carries no enum at spec.manifests.source.kind")
	}
	return kinds
}

// TestSourceKinds_AreTheEnumOfTheCRD holds the Go list equal to the schema's.
func TestSourceKinds_AreTheEnumOfTheCRD(t *testing.T) {
	want := acceptedSourceKinds(t)
	slices.Sort(want)
	want = slices.Compact(want)
	got := SourceKinds()
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("SourceKinds() = %v, the CRD accepts %v", got, want)
	}
}

func sourceRefOf(t *testing.T, helmRelease []byte) (kind, name, namespace string) {
	t.Helper()
	var hr map[string]interface{}
	if err := yaml.Unmarshal(helmRelease, &hr); err != nil {
		t.Fatalf("parse the HelmRelease: %v", err)
	}
	ref, found, err := unstructured.NestedStringMap(hr, "spec", "chart", "spec", "sourceRef")
	if err != nil || !found {
		t.Fatalf("spec.chart.spec.sourceRef: found=%v err=%v", found, err)
	}
	return ref["kind"], ref["name"], ref["namespace"]
}

// TestRender_EveryAcceptedSourceKindIsFluxReadyOrRefused: a source kind the
// CRD accepts renders a sourceRef kind Flux accepts for a chart, or is refused
// by name. Flux takes HelmRepository, GitRepository and Bucket there.
func TestRender_EveryAcceptedSourceKindIsFluxReadyOrRefused(t *testing.T) {
	fluxAccepts := map[string]bool{"HelmRepository": true, "GitRepository": true, "Bucket": true}
	rendered := 0
	for _, kind := range acceptedSourceKinds(t) {
		in := baseInputs()
		in.SourceKind = kind
		in.SourceRef = "my-charts"
		res, err := Render(in)
		if err != nil {
			if !strings.Contains(err.Error(), kind) {
				t.Errorf("source kind %s: the refusal does not name it: %v", kind, err)
			}
			continue
		}
		rendered++
		gotKind, gotName, _ := sourceRefOf(t, res.HelmReleaseYAML)
		if !fluxAccepts[gotKind] {
			t.Errorf("source kind %s renders sourceRef kind %s, which Flux refuses for a chart", kind, gotKind)
		}
		if gotName != "my-charts" {
			t.Errorf("source kind %s: sourceRef name = %q, want my-charts", kind, gotName)
		}
	}
	if rendered == 0 {
		t.Error("no accepted source kind renders a release")
	}
}

// TestRender_HelmChartNamesItsOwnRepository: a card names its own chart
// repository with the word the CRD accepts.
func TestRender_HelmChartNamesItsOwnRepository(t *testing.T) {
	in := baseInputs()
	in.SourceKind = SourceKindHelmChart
	in.SourceRef = "my-charts"
	res, err := Render(in)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	kind, name, namespace := sourceRefOf(t, res.HelmReleaseYAML)
	if kind != "HelmRepository" || name != "my-charts" || namespace != "flux-system" {
		t.Errorf("sourceRef = %s %s/%s, want HelmRepository flux-system/my-charts", kind, namespace, name)
	}
}

// TestRender_RefusesASourceFluxWouldRefuse: a chart address in ref and a kind
// nobody knows stop at the render, with the field in the message.
func TestRender_RefusesASourceFluxWouldRefuse(t *testing.T) {
	for name, tc := range map[string]struct{ kind, ref, want string }{
		"a chart address as ref": {SourceKindHelmChart, "oci://registry.example/charts/shop:1.0.0", "spec.manifests.source.ref"},
		"an unknown kind":        {"OCIRepository", "my-charts", "spec.manifests.source.kind"},
	} {
		t.Run(name, func(t *testing.T) {
			in := baseInputs()
			in.SourceKind, in.SourceRef = tc.kind, tc.ref
			_, err := Render(in)
			if err == nil {
				t.Fatal("rendered a release Flux refuses")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %s", err, tc.want)
			}
		})
	}
}
