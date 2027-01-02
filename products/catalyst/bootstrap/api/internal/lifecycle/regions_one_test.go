package lifecycle

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// oneSeed is a Sovereign that was made with one region and has been handed
// over: one base Workspace, one document, the root Kustomizations in the only
// folder there is, no replica and no peer list.
func oneSeed(t *testing.T) nrFiles {
	t.Helper()
	f := nrSeed(t, nrSecondary)
	second, first := nrDir(nrSecondary), nrDir(nrPrimary)
	for path, content := range f {
		if name, ok := strings.CutPrefix(path, second); ok {
			if _, held := f[first+name]; !held {
				f[first+name] = content
			}
			delete(f, path)
		}
	}
	f.setList(nrList("mct1"))
	for k, v := range map[string]string{regionsJSONKey: `[{"cloudRegion":"hw-mct1-prod","workerCount":2}]`, configuredRegionsKey: `["hw-mct1-prod"]`,
		"SOVEREIGN_REPLICA_REGION": "", "SOVEREIGN_CNPG_INSTANCES": "1", "CONTINUUM_ENABLED": "false", "CILIUM_NATIVE_ROUTING_CIDR": "10.42.0.0/15",
		"SOVEREIGN_ENABLE_SHARED_PG": "true", "SOVEREIGN_HARBOR_PG_OWN_CLUSTER": "false", "SOVEREIGN_HARBOR_PG_HOST": sharedPGHost,
		"SOVEREIGN_GITEA_PG_HOST": sharedPGHost, "SOVEREIGN_KEYCLOAK_PG_HOST": sharedPGHost, "RELEASE_SYNC_SCHEDULE": "0 */6 * * *"} {
		f.setVar(t, nrPrimary, k, v, false)
	}
	f.setVar(t, nrPrimary, peersKey, "", true)
	return f
}

// A Sovereign with one region gets a second one from the first one's document:
// every key is the one a second region has, or is left to its first boot.
func TestASovereignOfOneRegionGetsASecond(t *testing.T) {
	w := nrWriter(t, oneSeed(t))
	before := nrData(t, w, kkPath(nrPrimary))
	rec := nrDo(t, nrNewRoute(w, nrReader(nrShared(), nil)), kkOwner, nrBody)
	paths := append([]string{winPath(nrPrimary), inPath(nrPrimary), nrDir(nrPrimary) + "unit-web-inputs.yaml", kkPath(nrPrimary)}, nrNewPaths(nrNew)...)
	winAccepted(t, w, rec, paths, "add-region: "+nrNew)
	lists := map[string]string{regionsJSONKey: `[{"cloudRegion":"hw-mct1-prod","workerCount":2},{"cloudRegion":"hw-dxb1-prod","workerCount":3}]`,
		configuredRegionsKey: `["hw-mct1-prod","hw-dxb1-prod"]`}
	// The first region's document changes in its two lists alone.
	first := maps.Clone(before)
	maps.Copy(first, lists)
	if got := nrData(t, w, kkPath(nrPrimary)); !reflect.DeepEqual(got, first) {
		t.Errorf("the first region's variables\n%v\nwant\n%v", got, first)
	}
	want := nrLeftOut(maps.Clone(before))
	maps.Copy(want, lists)
	maps.Copy(want, localConsume)
	maps.Copy(want, nrFill(nrNew))
	maps.Copy(want, map[string]string{"SOVEREIGN_REGION_KEY": nrNew, "SOVEREIGN_REGION_CANONICAL_LABEL": nrNew, "SOVEREIGN_REGION_ID": nrNew,
		regionRoleKey: "secondary", "SECONDARY_HR_SUSPEND": "true", "SECONDARY_EDGE_SUSPEND": "false", "REGISTRY_HOST": nrRegistry,
		"SOVEREIGN_REPLICA_REGION": nrNew, "SOVEREIGN_CNPG_INSTANCES": "2", "CONTINUUM_ENABLED": "true", meshIDKey: "2",
		"SOVEREIGN_GITEA_PG_HOST": sharedPGMesh, "SOVEREIGN_KEYCLOAK_PG_HOST": sharedPGMesh})
	// Its first boot knows its name in the mesh and its peers; a wrong value in
	// Git would win over them.
	delete(want, meshNameKey)
	got := nrData(t, w, kkPath(nrNew))
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the second region's variables\n%v\nwant\n%v", got, want)
	}
	for _, k := range []string{meshNameKey, peersKey, "CILIUM_MESH_ENABLED", "CILIUM_MESH_AUTH_MODE"} {
		if v, held := got[k]; held {
			t.Errorf("the second region's document holds %s=%q", k, v)
		}
	}
	if nrAnnotation(nrObj(t, w, kkPath(nrNew)), ssaAnnotation) != "Merge" {
		t.Error("the second region's document takes the first boot's keys away")
	}

	// The third region's template is the second, whose document has no name in
	// the mesh and no peers.
	rec = nrDo(t, nrNewRoute(w, nrReader(nrShared(), nil)), kkOwner, `{"code":"ruh1","role":"secondary","workerCount":1}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("the third region: %d %s", rec.Code, rec.Body)
	}
	third := nrData(t, w, kkPath("hw-ruh1-prod"))
	for k, v := range map[string]string{meshIDKey: "3", "SOVEREIGN_REGION_KEY": "hw-ruh1-prod", "SOVEREIGN_REGISTRY_STORAGE_PATH": "regions/hw-ruh1-prod",
		"SOVEREIGN_REPLICA_REGION": nrNew, "CILIUM_NATIVE_ROUTING_CIDR": widePodRange, "SOVEREIGN_REGISTRY_FILL": "true"} {
		if third[k] != v {
			t.Errorf("the third region: %s = %q, want %q", k, third[k], v)
		}
	}
	if _, held := third[meshNameKey]; held {
		t.Errorf("the third region's document holds %s=%q", meshNameKey, third[meshNameKey])
	}
	// Each code is one name in the mesh for the third region as well.
	rec = nrDo(t, nrNewRoute(w, nrReader(nrShared(), nil)), kkOwner, `{"code":"dxb2","role":"secondary","workerCount":1}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"mesh-name-taken"`) {
		t.Errorf("a code that differs in digits only: %d %s", rec.Code, rec.Body)
	}
}

func TestASovereignOfOneRegionRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		seed func(t *testing.T, f nrFiles)
		body string
		code string // empty: accepted
	}{
		"a code whose mesh name the first region has": {body: `{"code":"mct2","role":"secondary","workerCount":1}`, code: "mesh-name-taken"},
		"the same where the names keep the digits": {body: `{"code":"mct2","role":"secondary","workerCount":1}`,
			seed: func(t *testing.T, f nrFiles) { f.setVar(t, nrPrimary, meshNameKey, "sov-mct1", false) }},
		"a first region without a name in the mesh": {seed: func(t *testing.T, f nrFiles) { f.setVar(t, nrPrimary, meshNameKey, "", true) }},
		"a peer list that says the mesh is off":     {seed: func(t *testing.T, f nrFiles) { f.setVar(t, nrPrimary, peersKey, "", false) }},
		"a second entry whose region has no folder": {seed: func(_ *testing.T, f nrFiles) { f.setList(nrList("mct1", "sll1")) }, code: "no-secondary"},
		"a second folder that is no secondary": {seed: func(t *testing.T, f nrFiles) {
			f[kkPath(nrSecondary)] = nrDoc(t, nrVars(nrSecondary, "standby", "mesh-sll", "2"))
		}, code: "no-secondary"},
		"the region is no primary": {seed: func(t *testing.T, f nrFiles) { f.setVar(t, nrPrimary, regionRoleKey, "secondary", false) }, code: "no-primary"},
		"a root file with values of the first region": {seed: func(_ *testing.T, f nrFiles) {
			f[nrDir(nrPrimary)+"bootstrap-kit.yaml"] = []byte("metadata:\n  name: bootstrap-kit\nspec:\n  postBuild:\n    substitute:\n      CLUSTER_MESH_ID: \"1\"\n")
		}, code: "bad-document"},
		"a root file that names the first region": {seed: func(_ *testing.T, f nrFiles) {
			f[nrDir(nrPrimary)+"bootstrap-kit.yaml"] = []byte("metadata:\n  name: bootstrap-kit\nspec:\n  path: ./clusters/x/regions/" + nrPrimary + "\n")
		}, code: "bad-document"},
		"a copied key that names the first region": {seed: func(t *testing.T, f nrFiles) { f.setVar(t, nrPrimary, "SOVEREIGN_TIME_ZONE", nrPrimary, false) }, code: "unknown-region-key"},
	} {
		t.Run(name, func(t *testing.T) {
			f := oneSeed(t)
			if c.seed != nil {
				c.seed(t, f)
			}
			w := nrWriter(t, f)
			body := c.body
			if body == "" {
				body = nrBody
			}
			rec := nrDo(t, nrNewRoute(w, nrReader(nrShared(), nil)), kkOwner, body)
			var got struct{ Error string }
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			want, commits := http.StatusAccepted, 1
			if c.code != "" {
				want, commits = http.StatusConflict, 0
			}
			if rec.Code != want || got.Error != c.code || len(w.Commits()) != commits {
				t.Fatalf("%s", fmt.Sprint(rec.Code, " ", rec.Body, " commits ", len(w.Commits()), "; want ", want, " ", c.code))
			}
			if want != http.StatusAccepted {
				return
			}
			var resp struct{ Region string }
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if v, held := nrData(t, w, kkPath(resp.Region))[peersKey]; held {
				t.Errorf("the second region's document holds %s=%q, which would switch its mesh off", peersKey, v)
			}
		})
	}
}
