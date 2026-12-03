package intent

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// kitSlots are the HelmReleases of the bootstrap kit whose chart seeds an
// Application, each of which reads its key of the platform placement.
var kitSlots = []string{
	"bp-cnpg-pair", "bp-gitea", "bp-grafana", "bp-guacamole", "bp-harbor", "bp-keycloak", "bp-newapi",
	"bp-openbao", "bp-postgres-shared", "bp-postgres-shared-b", "bp-postgres-shared-c", "bp-powerdns", "bp-valkey",
}

// seededApp is a chart-seeded Application of HelmRelease helmRelease with
// this placement and these regions.
func seededApp(ns, name, helmRelease string, placement interface{}, regions ...interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{BootstrapOwnedLabel: "true"}},
		"spec": map[string]interface{}{
			"bootstrap":   true,
			"helmRelease": map[string]interface{}{"name": helmRelease, "namespace": "flux-system"},
			"placement":   placement,
			"regions":     regions,
		},
	}}
}

// release is a HelmRelease of flux-system whose valuesFrom holds from.
func release(name string, from ...interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": name, "namespace": "flux-system"},
		"spec":     map[string]interface{}{"valuesFrom": from},
	}}
}

// placementEntry is the valuesFrom entry of a slot that reads key.
func placementEntry(key string) map[string]interface{} {
	return map[string]interface{}{"kind": "ConfigMap", "name": "platform-placement", "valuesKey": key, "optional": true}
}

// kitReleases are the HelmReleases of kitSlots, each reading "<name>.yaml"
// after an entry of another object, and one release that reads no key.
func kitReleases() []*unstructured.Unstructured {
	other := map[string]interface{}{"kind": "Secret", "name": "object-storage", "valuesKey": "s3-bucket", "targetPath": "backup.bucket"}
	out := []*unstructured.Unstructured{release("bp-kyverno", other)}
	for _, s := range kitSlots {
		out = append(out, release(s, other, placementEntry(s+".yaml")))
	}
	return out
}

// placementFile reads the committed platform placement of d's Sovereign.
func placementFile(t *testing.T, f *flux, d Deps) (*unstructured.Unstructured, map[string]interface{}, string) {
	t.Helper()
	b, sha, err := f.Read(context.Background(), gitwrite.FleetIntent(d.FQDN), OfferRepo, PlacementPath(d.FQDN))
	if err != nil {
		t.Fatalf("read %s: %v", PlacementPath(d.FQDN), err)
	}
	obj, ok := parseFile(b)
	if !ok {
		t.Fatalf("%s holds no object", PlacementPath(d.FQDN))
	}
	data, _, _ := unstructured.NestedMap(obj.Object, "data")
	return obj, data, sha
}

const (
	emptyIntent   = "bootstrapOwned:\n  intent: {}\n"
	harborLive    = "bootstrapOwned:\n  intent:\n    placement: singleton\n    regions:\n    - platform-bootstrap-owned-host\n"
	sharedPGLive  = "bootstrapOwned:\n  intent:\n    placement:\n      mode: active-hot-standby\n    regions:\n    - platform-bootstrap-owned-host\n"
	harborEdited  = "bootstrapOwned:\n  intent:\n    placement:\n      mode: active-hot-standby\n    regions:\n    - fsn\n    - hel\n"
	placementPath = "clusters/example.invalid/intent/platform/placement.yaml"
)

func TestReadsPlacement(t *testing.T) {
	for _, c := range []struct {
		what string
		hr   *unstructured.Unstructured
		key  string
		ok   bool
	}{
		{"an entry with its key", release("bp-harbor", placementEntry("bp-harbor.yaml")), "bp-harbor.yaml", true},
		{"an entry without a key reads values.yaml", release("bp-harbor", map[string]interface{}{"kind": "ConfigMap", "name": "platform-placement"}), "values.yaml", true},
		{"a Secret of that name", release("bp-harbor", map[string]interface{}{"kind": "Secret", "name": "platform-placement", "valuesKey": "x"}), "", false},
		{"another ConfigMap", release("bp-harbor", map[string]interface{}{"kind": "ConfigMap", "name": "bp-harbor-topology", "valuesKey": "values.yaml"}), "", false},
		{"no valuesFrom", release("bp-harbor"), "", false},
		{"nil", nil, "", false},
	} {
		if key, ok := ReadsPlacement(c.hr); key != c.key || ok != c.ok {
			t.Errorf("%s: %q %v; want %q %v", c.what, key, ok, c.key, c.ok)
		}
	}
	other := release("bp-harbor", placementEntry("bp-harbor.yaml"))
	other.SetNamespace("harbor")
	if _, ok := ReadsPlacement(other); ok {
		t.Error("a HelmRelease of namespace harbor reads the ConfigMap of flux-system; want it not to")
	}
}

// The export writes one ConfigMap with the key of every HelmRelease that
// reads one: the placement and regions of the live chart-seeded Application
// the HelmRelease renders, the empty intent when none runs. Applications that
// are not chart-seeded, or whose HelmRelease reads no key, are left out.
func TestExportPlacementWritesTheKeyOfEveryHelmReleaseThatReadsOne(t *testing.T) {
	f, _, d := newTest(t)
	notSeeded := seededApp("gitea", "gitea", "bp-gitea", "active-active", "fsn", "hel")
	notSeeded.SetLabels(nil)
	apps := []*unstructured.Unstructured{
		seededApp("shared-data", "shared-pg", "bp-postgres-shared", map[string]interface{}{"mode": "active-hot-standby"}, "platform-bootstrap-owned-host"),
		seededApp("harbor", "harbor", "bp-harbor", "singleton", "platform-bootstrap-owned-host"),
		seededApp("kyverno", "kyverno", "bp-kyverno", "active-active", "fsn", "hel"),
		app(t, "site"), // an Organization's Application
		notSeeded,
	}
	added, err := ExportPlacement(context.Background(), d, apps, kitReleases())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(added, kitSlots) {
		t.Fatalf("added %v; want every slot %v", added, kitSlots)
	}
	commits := f.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{placementPath}) || commits[0].Repo.Owner+"/"+commits[0].Repo.Name != "openova/sovereign-regions" ||
		!strings.HasPrefix(commits[0].Message, "Export platform placement\n") || !strings.Contains(commits[0].Message, "Requested-Via: controller") ||
		commits[0].Committer.Name != "catalyst-fleet-bot" {
		t.Fatalf("commits %+v; want one commit of %s to openova/sovereign-regions by catalyst-fleet-bot, via controller", commits, placementPath)
	}
	obj, data, _ := placementFile(t, f, d)
	if obj.GetAPIVersion() != "v1" || obj.GetKind() != "ConfigMap" || obj.GetName() != "platform-placement" || obj.GetNamespace() != "flux-system" ||
		obj.GetLabels()["reconcile.fluxcd.io/watch"] != "Enabled" || obj.GetLabels()["app.kubernetes.io/managed-by"] != "flux" ||
		obj.GetAnnotations()[ChangeIDAnnotation] == "" || !strings.Contains(commits[0].Message, "Change-Id: "+obj.GetAnnotations()[ChangeIDAnnotation]+"\n") {
		t.Fatalf("the file holds %s %s/%s labels %v annotations %v; want ConfigMap flux-system/platform-placement watched by Flux, with the change of the commit",
			obj.GetKind(), obj.GetNamespace(), obj.GetName(), obj.GetLabels(), obj.GetAnnotations())
	}
	var keys []string
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"bp-cnpg-pair.yaml", "bp-gitea.yaml", "bp-grafana.yaml", "bp-guacamole.yaml", "bp-harbor.yaml", "bp-keycloak.yaml", "bp-newapi.yaml",
		"bp-openbao.yaml", "bp-postgres-shared-b.yaml", "bp-postgres-shared-c.yaml", "bp-postgres-shared.yaml", "bp-powerdns.yaml", "bp-valkey.yaml"}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys %v; want %v", keys, want)
	}
	for key, doc := range map[string]string{"bp-harbor.yaml": harborLive, "bp-postgres-shared.yaml": sharedPGLive, "bp-gitea.yaml": emptyIntent, "bp-cnpg-pair.yaml": emptyIntent} {
		if data[key] != doc {
			t.Errorf("%s holds %q; want %q", key, data[key], doc)
		}
	}
}

// A file that holds every key read is never committed again, nor is one when
// no HelmRelease reads a key; a file that lacks a key gets that key and keeps
// every other as it is.
func TestExportPlacementAddsOnlyTheMissingKeys(t *testing.T) {
	f, _, d := newTest(t)
	harbor := seededApp("harbor", "harbor", "bp-harbor", "singleton", "platform-bootstrap-owned-host")
	if added, err := ExportPlacement(context.Background(), d, []*unstructured.Unstructured{harbor}, []*unstructured.Unstructured{release("bp-kyverno")}); err != nil || added != nil || len(f.Commits()) != 0 {
		t.Fatalf("export when no HelmRelease reads a key: added %v, %v, %d commits; want nothing", added, err, len(f.Commits()))
	}
	if _, err := ExportPlacement(context.Background(), d, nil, kitReleases()); err != nil {
		t.Fatal(err)
	}
	added, err := ExportPlacement(context.Background(), d, []*unstructured.Unstructured{harbor}, kitReleases())
	if err != nil || added != nil || len(f.Commits()) != 1 {
		t.Fatalf("second export: added %v, %v, %d commits; want nothing added and no second commit", added, err, len(f.Commits()))
	}
	_, data, _ := placementFile(t, f, d)
	delete(data, "bp-harbor.yaml")
	data["bp-gitea.yaml"] = "bootstrapOwned:\n  intent:\n    placement: active-active\n"
	b, err := Serialize(placementObject(data))
	if err != nil {
		t.Fatal(err)
	}
	f.Put(OfferRepo, placementPath, b)
	added, err = ExportPlacement(context.Background(), d, []*unstructured.Unstructured{harbor}, kitReleases())
	if err != nil || !reflect.DeepEqual(added, []string{"bp-harbor"}) || len(f.Commits()) != 2 {
		t.Fatalf("export of a file without bp-harbor.yaml: added %v, %v, %d commits; want bp-harbor added in a second commit", added, err, len(f.Commits()))
	}
	_, data, _ = placementFile(t, f, d)
	if data["bp-harbor.yaml"] != harborLive || data["bp-gitea.yaml"] != "bootstrapOwned:\n  intent:\n    placement: active-active\n" || len(data) != len(kitSlots) {
		t.Fatalf("data %v; want bp-harbor.yaml from the live Application and bp-gitea.yaml as it was", data)
	}
}

func TestExportPlacementRefusesAnFQDNThatNamesNoFolder(t *testing.T) {
	f, _, d := newTest(t)
	d.FQDN = "a/b"
	if _, err := ExportPlacement(context.Background(), d, nil, kitReleases()); !errors.Is(err, ErrInvalid) || len(f.Commits()) != 0 {
		t.Fatalf("export with FQDN a/b: %v, %d commits; want ErrInvalid and no commit", err, len(f.Commits()))
	}
}

// An update changes the key its HelmRelease reads alone, and is applied once
// the cache shows the ConfigMap carrying the change.
func TestUpdatePlacementChangesTheKeyOfTheSlotOnly(t *testing.T) {
	f, c, d := newTest(t)
	apps := []*unstructured.Unstructured{
		seededApp("harbor", "harbor", "bp-harbor", "singleton", "platform-bootstrap-owned-host"),
		seededApp("shared-data", "shared-pg", "bp-postgres-shared", map[string]interface{}{"mode": "active-hot-standby"}, "platform-bootstrap-owned-host"),
	}
	if _, err := ExportPlacement(context.Background(), d, apps, kitReleases()); err != nil {
		t.Fatal(err)
	}
	_, before, sha := placementFile(t, f, d)
	out, err := UpdatePlacement(context.Background(), d, release("bp-harbor", placementEntry("bp-harbor.yaml")), map[string]interface{}{"mode": "active-hot-standby"}, []string{"fsn", "hel"}, "", testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	obj, after, newSHA := placementFile(t, f, d)
	commits := f.Commits()
	if len(commits) != 2 || !strings.HasPrefix(commits[1].Message, "Place bp-harbor\n") || commits[1].Author != testUser || !strings.Contains(commits[1].Message, "Requested-Via: api") {
		t.Fatalf("commits %+v; want the export and one commit \"Place bp-harbor\" by the user", commits)
	}
	if after["bp-harbor.yaml"] != harborEdited {
		t.Fatalf("bp-harbor.yaml holds %q; want %q", after["bp-harbor.yaml"], harborEdited)
	}
	delete(before, "bp-harbor.yaml")
	delete(after, "bp-harbor.yaml")
	if !reflect.DeepEqual(before, after) || before["bp-postgres-shared.yaml"] != sharedPGLive {
		t.Fatalf("the other keys changed: before %v, after %v", before, after)
	}
	if !out.Applied || out.State != "" || out.ETag != newSHA || newSHA == sha || len(out.Targets) != 1 ||
		out.Targets[0] != (Target{APIVersion: "v1", Kind: "ConfigMap", Namespace: "flux-system", Name: "platform-placement", Path: placementPath, Op: gitwrite.OpUpsert}) ||
		obj.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID || obj.GetLabels()[FluxWatchLabel] != FluxWatchEnabled {
		t.Fatalf("outcome %+v, file annotations %v labels %v; want applied, the ConfigMap as target and the change on the file", out, obj.GetAnnotations(), obj.GetLabels())
	}
	if cm := c.Get(testCluster, "configmap", "flux-system", "platform-placement"); cm == nil || cm.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("the cache holds %v; want the ConfigMap with change %s", cm, out.ChangeID)
	}
}

func TestUpdatePlacementRefusals(t *testing.T) {
	f, _, d := newTest(t)
	harbor := release("bp-harbor", placementEntry("bp-harbor.yaml"))
	if _, err := UpdatePlacement(context.Background(), d, harbor, "singleton", []string{"fsn"}, "", testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotReady) {
		t.Fatalf("update before the export: %v; want ErrNotReady", err)
	}
	if _, err := ExportPlacement(context.Background(), d, nil, kitReleases()); err != nil {
		t.Fatal(err)
	}
	for _, hr := range []*unstructured.Unstructured{release("bp-kyverno"), nil} {
		if _, err := UpdatePlacement(context.Background(), d, hr, "singleton", []string{"fsn"}, "", testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNoPlacementKey) {
			t.Fatalf("update through a HelmRelease that reads no key (%v): %v; want ErrNoPlacementKey", hr, err)
		}
	}
	_, _, sha := placementFile(t, f, d)
	_, err := UpdatePlacement(context.Background(), d, harbor, "singleton", []string{"fsn"}, "0000000000000000000000000000000000000000", testUser, gitwrite.ViaAPI)
	var conflict *gitwrite.ConflictError
	if !errors.As(err, &conflict) || conflict.Current != sha {
		t.Fatalf("update with a stale If-Match: %v; want a conflict naming %s", err, sha)
	}
	if n := len(f.Commits()); n != 1 {
		t.Fatalf("%d commits; want the export alone", n)
	}
}

// EditPlacement leaves every Application that is not chart-seeded to the
// route; for a chart-seeded one it answers each kind of request itself.
func TestEditPlacementAnswers(t *testing.T) {
	f, c, d := newTest(t)
	if _, err := ExportPlacement(context.Background(), d, nil, kitReleases()); err != nil {
		t.Fatal(err)
	}
	c.set(release("bp-harbor", placementEntry("bp-harbor.yaml")))
	c.set(release("bp-kyverno"))
	var asked []string
	deps := func(_ context.Context, org string) (Deps, error) { asked = append(asked, org); return d, nil }
	harbor := seededApp("harbor", "harbor", "bp-harbor", "singleton", "platform-bootstrap-owned-host")
	edited := seededApp("harbor", "harbor", "bp-harbor", map[string]interface{}{"mode": "active-hot-standby"}, "fsn", "hel")
	put := func(e PlacementEdit) (bool, *httptest.ResponseRecorder) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/x", bytes.NewReader(nil))
		return EditPlacement(rec, req, deps, e, testUser), rec
	}
	if done, rec := put(PlacementEdit{Live: app(t, "site"), Edited: app(t, "site"), Placement: true}); done || rec.Body.Len() != 0 {
		t.Fatalf("an Organization's Application: %v %q; want it left to the route", done, rec.Body.String())
	}
	done, rec := put(PlacementEdit{Live: harbor, Edited: edited, Placement: true, Other: true})
	if !done || rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"managed-by-git"`) || !strings.Contains(rec.Body.String(), `"owner":"bp-harbor"`) {
		t.Fatalf("placement and a field of the chart: %d %s; want 409 managed-by-git owned by bp-harbor", rec.Code, rec.Body.String())
	}
	if done, rec = put(PlacementEdit{Live: harbor, Edited: harbor, Answer: map[string]string{"name": "harbor"}}); !done || rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"name":"harbor"}` {
		t.Fatalf("a request that sets nothing: %d %s; want 200 with the answer", rec.Code, rec.Body.String())
	}
	if n := len(f.Commits()); n != 1 || len(asked) != 0 {
		t.Fatalf("%d commits, dependencies asked for %v; want the export alone and no dependencies asked", n, asked)
	}
	kyverno := seededApp("kyverno", "kyverno", "bp-kyverno", "singleton", "fsn")
	if done, rec = put(PlacementEdit{Live: kyverno, Edited: kyverno, Placement: true}); !done || rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"owner":"bp-kyverno"`) || len(f.Commits()) != 1 {
		t.Fatalf("placement of an Application whose HelmRelease reads no key: %d %s; want 409 managed-by-git and no commit", rec.Code, rec.Body.String())
	}
	if done, rec = put(PlacementEdit{Live: harbor, Edited: edited, Placement: true}); !done || rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"state":"committed"`) ||
		!strings.Contains(rec.Body.String(), `"repo":"openova/sovereign-regions"`) || !strings.Contains(rec.Body.String(), `"path":"`+placementPath+`"`) {
		t.Fatalf("a placement edit: %d %s; want 202 committed to openova/sovereign-regions for %s", rec.Code, rec.Body.String(), placementPath)
	}
	if _, data, _ := placementFile(t, f, d); data["bp-harbor.yaml"] != harborEdited || len(f.Commits()) != 2 || !reflect.DeepEqual(asked, []string{PlatformOrg, PlatformOrg}) {
		t.Fatalf("bp-harbor.yaml %q, %d commits, asked %q; want the edited placement in a second commit, the platform asked for twice", data["bp-harbor.yaml"], len(f.Commits()), asked)
	}
}

// kitDir is the bootstrap kit of the Sovereign template, from this package.
const kitDir = "../../../../../../clusters/_template/bootstrap-kit"

// The HelmReleases of the kit that read the platform placement are kitSlots,
// each reading its own key "<name>.yaml", optionally (ReadsPlacement is what
// the export and the route use); every HelmRelease whose values configure
// bootstrapOwned (its chart seeds an Application) is one of them.
func TestKitSlotsReadTheirKeyOfThePlatformPlacement(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(kitDir, "*.yaml"))
	if err != nil || len(files) < len(kitSlots) {
		t.Fatalf("the kit at %s: %d files, %v", kitDir, len(files), err)
	}
	var reading, seeding []string
	for _, file := range files {
		raw, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range strings.Split("\n"+string(raw), "\n---") {
			doc := map[string]interface{}{}
			if err := yaml.Unmarshal([]byte(part), &doc); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			if doc["kind"] != "HelmRelease" {
				continue
			}
			hr := &unstructured.Unstructured{Object: doc}
			if _, ok, _ := unstructured.NestedMap(hr.Object, "spec", "values", "bootstrapOwned"); ok {
				seeding = append(seeding, hr.GetName())
			}
			from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
			for _, e := range from {
				if m, _ := e.(map[string]interface{}); m["name"] == PlacementName && !reflect.DeepEqual(m, placementEntry(hr.GetName()+".yaml")) {
					t.Errorf("%s: HelmRelease %s reads %v; want %v", filepath.Base(file), hr.GetName(), m, placementEntry(hr.GetName()+".yaml"))
				}
			}
			if key, ok := ReadsPlacement(hr); ok && key == hr.GetName()+".yaml" {
				reading = append(reading, hr.GetName())
			}
		}
	}
	sort.Strings(reading)
	sort.Strings(seeding)
	if !reflect.DeepEqual(reading, kitSlots) {
		t.Fatalf("the HelmReleases that read their key of %s are %v; want %v", PlacementName, reading, kitSlots)
	}
	want := []string{"bp-gitea", "bp-grafana", "bp-guacamole", "bp-harbor", "bp-keycloak", "bp-newapi", "bp-openbao",
		"bp-postgres-shared", "bp-postgres-shared-b", "bp-postgres-shared-c", "bp-powerdns", "bp-valkey"}
	if !reflect.DeepEqual(seeding, want) {
		t.Fatalf("the HelmReleases that configure bootstrapOwned are %v; want %v, each of kitSlots", seeding, want)
	}
}
