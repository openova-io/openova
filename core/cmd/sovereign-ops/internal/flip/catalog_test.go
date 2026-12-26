package flip

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"sigs.k8s.io/yaml"
)

const candidate = "20261224T010203Z-0123abc"

func catPath(region string) string {
	return "clusters/" + fqdn + "/regions/" + region + "/platform/root/" + catalog
}

// catalogDoc is a source-catalog.yaml as seed-repo commits it from the object
// first boot wrote, at the origin over scheme.
func catalogDoc(scheme, tag string) []byte {
	insecure := ""
	if scheme == "http" {
		insecure = "  insecure: true\n"
	}
	return []byte("apiVersion: source.toolkit.fluxcd.io/v1\nkind: OCIRepository\nmetadata:\n  name: catalog\n  namespace: flux-system\n" +
		"spec:\n  interval: 10m\n  provider: generic\n" + insecure + "  ref:\n    tag: " + tag + "\n  url: oci://harbor.parent.invalid/release/catalyst-kit\n" +
		"  verify:\n    provider: cosign\n    secretRef:\n      name: cosign-pub\n")
}

func samePaths(got []string, want ...string) bool {
	got = append([]string{}, got...)
	sort.Strings(got)
	sort.Strings(want)
	return reflect.DeepEqual(got, want)
}

func readCatalog(t *testing.T, w gitwrite.Writer, region string) map[string]interface{} {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{region}), repo, catPath(region))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]interface{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m["spec"].(map[string]interface{})
}

// TestFlipMovesTheCatalogOfEveryRegion: the kit's source names the region's
// own registry with that registry's login, over https, and keeps the version,
// the interval and the signature check it had.
func TestFlipMovesTheCatalogOfEveryRegion(t *testing.T) {
	w := seeded(t)
	defer w.Close()
	if _, _, err := Flip(context.Background(), w, repo, fqdn, ""); err != nil {
		t.Fatal(err)
	}
	for region, host := range map[string]string{"region-a": "harbor.a." + fqdn, "region-b": "harbor.b." + fqdn} {
		want := map[string]interface{}{"interval": "10m", "provider": "generic",
			"ref": map[string]interface{}{"tag": release}, "url": "oci://" + host + "/openova-io/release/catalyst-kit",
			"secretRef": map[string]interface{}{"name": "ghcr-pull"},
			"verify":    map[string]interface{}{"provider": "cosign", "secretRef": map[string]interface{}{"name": "cosign-pub"}}}
		if got := readCatalog(t, w, region); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the catalog is %v, want %v", region, got, want)
		}
	}
}

// TestFlipMovesACatalogLeftBehind: a region whose variables an earlier
// release flipped, and whose catalog it left at the origin, is finished.
func TestFlipMovesACatalogLeftBehind(t *testing.T) {
	w := fake.New()
	defer w.Close()
	flipped, _, _, err := flipDocument(document(t, "harbor.a."+fqdn, "https"), "c1")
	if err != nil {
		t.Fatal(err)
	}
	w.Put(repo, docPath("region-a"), flipped)
	w.Put(repo, catPath("region-a"), catalogDoc("https", release))
	if _, _, err := Flip(context.Background(), w, repo, fqdn, release); err != nil {
		t.Fatal(err)
	}
	if c := w.Commits(); len(c) != 1 || !samePaths(c[0].Paths, catPath("region-a")) {
		t.Errorf("commits %+v, want the catalog alone", c)
	}
}

// TestFlipNamesARegionWithoutACatalogFile: nothing in Git moves its source,
// and the evidence says so.
func TestFlipNamesARegionWithoutACatalogFile(t *testing.T) {
	w := fake.New()
	defer w.Close()
	w.Put(repo, docPath("region-a"), document(t, "harbor.a."+fqdn, "https"))
	evidence, _, err := Flip(context.Background(), w, repo, fqdn, release)
	if err != nil || !strings.Contains(strings.Join(evidence, "\n"), "not in Git, so not moved: "+catPath("region-a")) {
		t.Errorf("evidence %v, err %v", evidence, err)
	}
}

// TestFlipNamesTheVersionOfACandidate: the region's own registry holds the
// running release by its version, so a catalog at a candidate takes the
// version, and without one nothing is committed.
func TestFlipNamesTheVersionOfACandidate(t *testing.T) {
	for _, running := range []string{"1.20261224.10203", ""} {
		w := seeded(t)
		w.Put(repo, catPath("region-b"), catalogDoc("https", candidate))
		_, _, err := Flip(context.Background(), w, repo, fqdn, running)
		if running == "" {
			if err == nil || !strings.Contains(err.Error(), candidate) || len(w.Commits()) != 0 {
				t.Errorf("no running version: err %v, %d commits", err, len(w.Commits()))
			}
		} else if ref := readCatalog(t, w, "region-b")["ref"]; err != nil || !reflect.DeepEqual(ref, map[string]interface{}{"tag": running}) {
			t.Errorf("err %v, the catalog's ref %v, want %s", err, ref, running)
		}
		w.Close()
	}
}

// TestFlipCatalogRefuses: what is not the kit's source, or a document that
// does not say where the kit lies, is an error.
func TestFlipCatalogRefuses(t *testing.T) {
	vars := document(t, "harbor.a."+fqdn, "https")
	for name, c := range map[string]struct{ catalog, vars []byte }{
		"another kind":    {[]byte(strings.Replace(string(catalogDoc("https", release)), "OCIRepository", "GitRepository", 1)), vars},
		"another name":    {[]byte(strings.Replace(string(catalogDoc("https", release)), "name: catalog", "name: other", 1)), vars},
		"no release path": {catalogDoc("https", release), []byte(strings.Replace(string(vars), "openova-io/release", `""`, 1))},
	} {
		if _, _, err := flipCatalog(c.catalog, c.vars, release, "c1"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestRunningRelease reads the version the kit records in the cluster.
func TestRunningRelease(t *testing.T) {
	c := &fakeCluster{paths: map[string]map[string]interface{}{releasePath: {"data": map[string]interface{}{keyRunning: release}}}}
	if v, err := runningRelease(context.Background(), c); err != nil || v != release {
		t.Errorf("running release %q, err %v", v, err)
	}
	if v, err := runningRelease(context.Background(), &fakeCluster{}); err != nil || v != "" {
		t.Errorf("no record: %q, err %v", v, err)
	}
}

// The flip names one release in every region's file, so it refuses regions
// that run different ones and names both.
func TestOneReleaseForEveryRegion(t *testing.T) {
	at := func(name, v string) Target {
		return Target{Name: name, Cluster: &fakeCluster{paths: map[string]map[string]interface{}{
			releasePath: {"data": map[string]interface{}{keyRunning: v}}}}}
	}
	if v, err := oneRelease(context.Background(), []Target{at("a", "1.2.3"), at("b", "1.2.3")}); err != nil || v != "1.2.3" {
		t.Errorf("same release: %q, err %v", v, err)
	}
	_, err := oneRelease(context.Background(), []Target{at("a", "1.2.3"), at("b", "1.2.4")})
	if err == nil || !strings.Contains(err.Error(), `a runs the release "1.2.3" and b runs "1.2.4"`) {
		t.Errorf("different releases: err %v", err)
	}
}
