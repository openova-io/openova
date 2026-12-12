package binding

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// attachEntry is a Context of alias files the chart of bp-object-bucket renders, whose path lies in pathNS's folder.
func attachEntry(pathNS string) map[string]interface{} {
	return map[string]interface{}{"name": "shop", "capability": "object-storage", "contract": "v1", "alias": "files",
		"consumer": map[string]interface{}{"namespace": "acme-prod"},
		"binding":  map[string]interface{}{"path": "mounted/data/" + pathNS + "/shared/binding-files/e1"}}
}

// TestAttach_ASharedImplementationTakesTheContextInTheBinding — the element of a shared implementation answers
// ModeShared and its binding carries the Context; any other element keeps its mode and has no Context.
func TestAttach_ASharedImplementationTakesTheContextInTheBinding(t *testing.T) {
	entry := attachEntry("acme-prod")
	bindings := map[string]interface{}{}
	shared := &Resolved{Requirement: capability.Requirement{Capability: "object-storage", Alias: "files"}, Placement: selfHosted}
	mode, r := Attach(bindings, shared, "bp-object-bucket", "acme-prod", entry, "create", "")
	if r != nil || mode != ModeShared {
		t.Fatalf("shared element: mode %q refusal %+v, want %q", mode, r, ModeShared)
	}
	b, _ := bindings["files"].(map[string]interface{})
	if !reflect.DeepEqual(b["context"], entry) {
		t.Fatalf("the shared binding carries no Context: %v", bindings)
	}

	own := &Resolved{Requirement: capability.Requirement{Capability: "postgres", Alias: "db"}}
	mode, r = Attach(bindings, own, "bp-postgres", "acme-prod", nil, "reuse", "pg-1")
	if r != nil || mode != "reuse" {
		t.Fatalf("own element: mode %q refusal %+v, want reuse", mode, r)
	}
	if b, _ := bindings["db"].(map[string]interface{}); b == nil || b["context"] != nil {
		t.Fatalf("the own element's binding: %v", bindings["db"])
	}
}

// TestAttach_AReuseOfAnotherSharedApplicationIsRefused — a reuse may name only the shared Application of the
// implementation; the binding is left untouched.
func TestAttach_AReuseOfAnotherSharedApplicationIsRefused(t *testing.T) {
	bindings := map[string]interface{}{}
	shared := &Resolved{Requirement: capability.Requirement{Capability: "object-storage", Alias: "files"}, Placement: selfHosted}
	_, r := Attach(bindings, shared, "bp-object-bucket", "acme-prod", attachEntry("acme-prod"), "reuse", "another-bucket")
	if r == nil || r.Status != http.StatusConflict || r.Code != "backing-shared-instance" {
		t.Fatalf("refusal %+v, want 409 backing-shared-instance", r)
	}
	if len(bindings) != 0 {
		t.Fatalf("a refused element wrote a binding: %v", bindings)
	}
}

// TestAttach_AContextTheChartRefusesStopsTheElement — the chart's own rules run first: a path outside the
// consumer's folder is refused with 422 before any binding is added.
func TestAttach_AContextTheChartRefusesStopsTheElement(t *testing.T) {
	bindings := map[string]interface{}{}
	shared := &Resolved{Requirement: capability.Requirement{Capability: "object-storage", Alias: "files"}, Placement: selfHosted}
	_, r := Attach(bindings, shared, "bp-object-bucket", "acme-prod", attachEntry("other"), "create", "")
	if r == nil || r.Status != http.StatusUnprocessableEntity || r.Code != "context-refused-by-chart" {
		t.Fatalf("refusal %+v, want 422 context-refused-by-chart", r)
	}
	if len(bindings) != 0 {
		t.Fatalf("a refused element wrote a binding: %v", bindings)
	}
}

// TestProviderTopology_TheConsumersRegionsDecide — two chosen regions are multi-region whatever the probe says;
// no chosen region asks the probe; a singleton runs in the first region only.
func TestProviderTopology_TheConsumersRegionsDecide(t *testing.T) {
	never := func() bool { t.Fatal("the probe was asked although regions were chosen"); return false }
	if topo, regions := ProviderTopology([]string{"r-a", "r-b"}, "single", "multi", never); topo != "multi" || len(regions) != 2 {
		t.Fatalf("two regions: %q %v", topo, regions)
	}
	if topo, _ := ProviderTopology(nil, "single", "multi", func() bool { return true }); topo != "multi" {
		t.Fatalf("no region, probe multi: %q", topo)
	}
	if topo, _ := ProviderTopology(nil, "single", "multi", func() bool { return false }); topo != "single" {
		t.Fatalf("no region, probe single: %q", topo)
	}
	if topo, regions := ProviderTopology([]string{"r-a", "r-b"}, "single", "singleton", never); topo != "singleton" || !reflect.DeepEqual(regions, []string{"r-a"}) {
		t.Fatalf("singleton: %q %v, want the first region only", topo, regions)
	}
}

// TestStampVersion_TheResolvedVersionWinsOverTheCatalogue — the Blueprint object's version first, the
// catalogue's second; neither leaves the object as it is.
func TestStampVersion_TheResolvedVersionWinsOverTheCatalogue(t *testing.T) {
	for _, c := range []struct{ resolved, fallback, want string }{
		{" 1.2.3 ", "0.9.0", "1.2.3"},
		{"", "0.9.0", "0.9.0"},
		{" ", "", ""},
	} {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{}}}
		StampVersion(obj, c.resolved, c.fallback)
		got, found, _ := unstructured.NestedString(obj.Object, "spec", "blueprintRef", "version")
		if got != c.want || found != (c.want != "") {
			t.Fatalf("StampVersion(%q, %q) = %q (found %v), want %q", c.resolved, c.fallback, got, found, c.want)
		}
	}
}

// TestWriteSections_AManagedInstanceWithoutAChartVersionIsNotWritten — a managed implementation whose catalogue
// names no chart version, or whose lookup fails, answers 503 and writes nothing to the regions' folders.
func TestWriteSections_AManagedInstanceWithoutAChartVersionIsNotWritten(t *testing.T) {
	for _, c := range []struct {
		name    string
		version ChartVersion
		want    string
	}{
		{"empty", func(context.Context, string) (string, error) { return " ", nil }, "the catalogue names none"},
		{"lookup", func(context.Context, string) (string, error) { return "", errors.New("catalogue unreachable") }, "catalogue unreachable"},
	} {
		w := newSharedTest(t)
		d := intent.Deps{Git: w, FQDN: sharedFQDN}
		r := WriteSections(context.Background(), d, "acme", []capability.Placement{managed}, c.version, "c1", sharedAuthor)
		if r == nil || r.Status != http.StatusServiceUnavailable || r.Code != "shared-section-not-written" ||
			!strings.Contains(r.Message, c.want) || !strings.Contains(r.Message, "(change c1)") {
			t.Fatalf("%s: refusal %+v, want 503 shared-section-not-written naming %q", c.name, r, c.want)
		}
		for _, region := range sharedRegions {
			if _, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(sharedFQDN, []string{managed.Module}, sharedRegions),
				compliance.FleetRepo, regionFile(sharedFQDN, region, managed.Module, ContextsFile)); !errors.Is(err, gitwrite.ErrNotFound) {
				t.Fatalf("%s: the section of region %s: %v, want none written", c.name, region, err)
			}
		}
	}
}

// TestRewriteSections_ARepositoryNotReadyAnswers503 — without the Organization's commit library the section cannot
// be rebuilt, and the repeated call says so instead of answering as if it were in place.
func TestRewriteSections_ARepositoryNotReadyAnswers503(t *testing.T) {
	never := func(context.Context, string) (string, error) {
		t.Fatal("a version was asked although nothing is rebuilt")
		return "", nil
	}
	r := RewriteSections(context.Background(), nil, nil, "acme", never, sharedAuthor)
	if r == nil || r.Status != http.StatusServiceUnavailable || r.Code != "shared-section-not-written" {
		t.Fatalf("refusal %+v, want 503 shared-section-not-written", r)
	}
}
