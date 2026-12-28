package bootstrapkit

// SOV-642: no release holds a place of helm-controller while it waits for what
// a release that has not started brings.
//
// helm-controller works on a fixed number of releases at once. A hook, an
// install that waits for its workloads and a Helm test each hold a place until
// they end; a release whose dependsOn is not Ready holds none. A release that
// writes a volume can start before the storage driver when nothing orders the
// two, and enough such releases fill every place: the driver they all wait for
// then has none to start in, until a timeout ends one of them.
//
// The rule, on what Flux applies in every provider pack, on the primary and on
// a secondary control plane:
//
//	P1  Every dependsOn names a release that is there, and no release waits
//	    for itself.
//	P2  A release that runs does not wait by a plain dependsOn for one that is
//	    suspended in the same region: it would wait for ever.
//	P3  storage-ready waits for the release that brings the storage driver of
//	    the pack, and that release waits for nothing that needs a volume.
//	P4  A release that writes a volume (spVolumes) waits for that driver.
//	P5  A release whose hook waits for the work of another (spHooks) waits for
//	    that release first, so its hook finds the work done.
//	P6  The number of places is stated, once, in the values of bp-flux.
//
// The test of a release that judges what comes later: B6 of
// function_test_bound_test.go. That spVolumes is whole:
// TestStoragePlaces_VolumesAreAllListed, which renders each chart.

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/yaml"
)

const (
	spGate  = "storage-ready"
	spFlux  = "platform/flux/chart/values.yaml"
	spPlace = "--concurrent="
)

// spVolumes are the releases of the kit whose chart writes a volume claim, a
// template of one, or a database cluster that asks for one.
var spVolumes = []string{
	"bp-bge", "bp-catalyst-platform", "bp-chargeback", "bp-cnpg-pair",
	"bp-dragonfly", "bp-gitea", "bp-grafana",
	"bp-harbor", "bp-kagent", "bp-keycloak", "bp-loki", "bp-mimir",
	"bp-model-gateway", "bp-nats-jetstream", "bp-openbao", "bp-ops-records",
	"bp-postgres-shared", "bp-postgres-shared-b", "bp-postgres-shared-c",
	"bp-powerdns", "bp-powerdns-admin", "bp-seaweedfs",
	"bp-speech", "bp-stalwart-sovereign", "bp-tempo", "bp-valkey", "bp-vllm",
}

// spHooks names, for a release whose hook waits for the work of another
// release, that release.
var spHooks = map[string]string{
	"bp-cert-manager-issuers":    "bp-cert-manager",
	"bp-external-secrets-stores": "bp-external-secrets",
	"bp-harbor":                  "bp-cnpg",
	"bp-powerdns":                "bp-cnpg",
}

// spUnrendered are the releases whose chart ftbRender cannot render with the
// kit's values alone, each with the reason and with what it was read to hold.
var spUnrendered = map[string]string{
	"bp-velero":                  "a targetPath of its valuesFrom has an index; it writes to the object store and claims no volume",
	"bp-huawei-cloud-controller": "it needs the values of its cloud; a controller without a volume",
}

// spRelease is a release of the kit as Flux applies it.
type spRelease struct {
	plain     []string // dependsOn without a readyExpr: waits until Ready
	asks      []string // dependsOn with a readyExpr
	suspended bool
}

var spRegions = map[string]map[string]string{
	"primary":   {"SECONDARY_HR_SUSPEND": "false", "SECONDARY_EDGE_SUSPEND": "true"},
	"secondary": {"SECONDARY_HR_SUSPEND": "true", "SECONDARY_EDGE_SUSPEND": "false"},
}

// spKit is the releases that the root's Kustomizations apply for a pack, with
// the pack's variables put in.
func spKit(t *testing.T, tree fstest.MapFS, pack string, region map[string]string) (map[string]spRelease, error) {
	t.Helper()
	vars := maps.Clone(region)
	docs, err := ppReadDocs(tree, ppProviders+"/"+pack+"/variables/provider-variables.yaml")
	if err != nil {
		return nil, err
	}
	for _, d := range docs {
		data, _ := ppGet(d, "data").(map[string]any)
		for k, v := range data {
			vars[k] = fmt.Sprint(v)
		}
	}
	out := map[string]spRelease{}
	children, mem := fbChildren(t, tree, fbRoot), ppMem(t, tree)
	for _, name := range slices.Sorted(maps.Keys(children)) {
		p := fbPath(children[name], pack)
		if !strings.HasPrefix(p, "./"+ppTree+"/") {
			continue // the Sovereign's own repository, not the kit
		}
		docs, err := ppFluxBuild(mem, p, fbStrings(ppGet(children[name], "spec", "components")), types.LoadRestrictionsNone)
		if name == "bootstrap-kit-crs" && err != nil && strings.Contains(err.Error(), "kustomization.yaml is empty") {
			continue // generated, and empty while no app has a document for it
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		for _, d := range docs {
			if fbStr(d, "kind") != "HelmRelease" {
				continue
			}
			r := spRelease{suspended: pgwSubstitute(fmt.Sprint(ppGet(d, "spec", "suspend")), vars) == "true"}
			deps, _ := ppGet(d, "spec", "dependsOn").([]any)
			for _, dep := range deps {
				m, _ := dep.(map[string]any)
				on := pgwSubstitute(fbStr(m, "name"), vars)
				if fbStr(m, "readyExpr") == "" {
					r.plain = append(r.plain, on)
				} else {
					r.asks = append(r.asks, on)
				}
			}
			out[fbStr(d, "metadata", "name")] = r
		}
	}
	return out, nil
}

// spReach is all that a release waits for by a plain dependsOn, itself
// included only when it waits for itself.
func spReach(kit map[string]spRelease, name string) map[string]bool {
	seen, todo := map[string]bool{}, slices.Clone(kit[name].plain)
	for len(todo) > 0 {
		k := todo[0]
		todo = todo[1:]
		if !seen[k] {
			seen[k] = true
			todo = append(todo, kit[k].plain...)
		}
	}
	return seen
}

// spProblems holds P1 to P5 on a repository tree for one pack and region.
func spProblems(t *testing.T, tree fstest.MapFS, pack, region string) []string {
	t.Helper()
	at := pack + ", " + region + ": "
	kit, err := spKit(t, tree, pack, spRegions[region])
	if err != nil {
		return []string{at + err.Error()}
	}
	var problems []string
	add := func(format string, a ...any) { problems = append(problems, at+fmt.Sprintf(format, a...)) }
	driver := fbStorage[pack]
	for _, name := range slices.Sorted(maps.Keys(kit)) {
		r := kit[name]
		for _, on := range slices.Concat(r.plain, r.asks) {
			if _, ok := kit[on]; !ok {
				add("P1 %s waits for %s, which is not a release of the kit", name, on)
			}
		}
		reach := spReach(kit, name)
		if reach[name] {
			add("P1 %s waits for itself", name)
		}
		for _, on := range r.plain {
			if !r.suspended && kit[on].suspended {
				add("P2 %s waits for %s, which is suspended here", name, on)
			}
		}
		if (name == spGate || slices.Contains(spVolumes, name)) && !reach[driver] {
			rule := "P4 " + name + " writes a volume and"
			if name == spGate {
				rule = "P3 " + name
			}
			add("%s does not wait for the storage driver %s", rule, driver)
		}
		if on := spHooks[name]; on != "" && !reach[on] {
			add("P5 the hook of %s waits for the work of %s, but the release does not wait for that release", name, on)
		}
	}
	for _, on := range slices.Sorted(maps.Keys(spReach(kit, driver))) {
		if on == spGate || slices.Contains(spVolumes, on) {
			add("P3 the storage driver %s waits for %s, which needs a volume", driver, on)
		}
	}
	if _, ok := kit[spGate]; !ok {
		add("P3 the kit has no %s", spGate)
	}
	return problems
}

// spPlaces is P6 on the values of bp-flux.
func spPlaces(values []byte) string {
	var v map[string]any
	if err := yaml.Unmarshal(values, &v); err != nil {
		return "P6 " + err.Error()
	}
	var stated []string
	for _, a := range fbStrings(ppGet(v, "flux2", "helmController", "container", "additionalArgs")) {
		if strings.HasPrefix(a, spPlace) {
			stated = append(stated, a)
		}
	}
	if len(stated) != 1 || !regexp.MustCompile(`^--concurrent=[1-9][0-9]*$`).MatchString(stated[0]) {
		return fmt.Sprintf("P6 helm-controller states its places as %q, want one %sN", stated, spPlace)
	}
	return ""
}

// TestStoragePlaces_EveryPackAndRegion holds P1 to P6 on the repository.
func TestStoragePlaces_EveryPackAndRegion(t *testing.T) {
	tree := ppRead(t)
	for _, pack := range fbPacks(tree) {
		for _, region := range slices.Sorted(maps.Keys(spRegions)) {
			if pack == "local" && region == "secondary" {
				continue // a pack for one machine
			}
			for _, p := range spProblems(t, tree, pack, region) {
				t.Error(p)
			}
		}
	}
	values, err := os.ReadFile(filepath.Join(repoRoot(t), spFlux))
	if err != nil {
		t.Fatal(err)
	}
	if p := spPlaces(values); p != "" {
		t.Errorf("%s: %s", spFlux, p)
	}
}

// TestStoragePlaces_RuleSeesAFault puts each fault into a copy of the tree.
func TestStoragePlaces_RuleSeesAFault(t *testing.T) {
	const gate = "    - name: ${STORAGE_DRIVER_RELEASE:=STORAGE_DRIVER_RELEASE-is-empty}\n"
	slot := func(f string) string { return ppKit + "/" + f }
	cases := []struct{ name, file, old, new, want string }{
		{"the gate does not wait for the driver", slot("15b-storage-ready.yaml"), gate, "", "P3 storage-ready does not wait for the storage driver"},
		{"the pack names no driver", ppProviders + "/aws/variables/provider-variables.yaml", "STORAGE_DRIVER_RELEASE:", "OTHER_NAME:", "P1 storage-ready waits for STORAGE_DRIVER_RELEASE-is-empty"},
		{"the pack names a driver of another cloud", ppProviders + "/aws/variables/provider-variables.yaml", `"bp-aws-ebs-csi"`, `"bp-hcloud-csi"`, "P1 storage-ready waits for bp-hcloud-csi"},
		{"a volume before the driver", slot("18-seaweedfs.yaml"), "    - name: storage-ready\n", "    - name: bp-flux\n", "P4 bp-seaweedfs writes a volume"},
		{"a circle", slot("15b-storage-ready.yaml"), gate, gate + "    - name: bp-seaweedfs\n", "P1 storage-ready waits for itself"},
		{"a plain wait for a suspended release", slot("18-seaweedfs.yaml"), "    - name: storage-ready\n", "    - name: storage-ready\n    - name: bp-catalyst-platform\n", "P2 bp-seaweedfs waits for bp-catalyst-platform"},
		{"a hook before its subject", slot("15a-external-secrets-stores.yaml"), "    - name: bp-external-secrets\n", "    - name: bp-flux\n", "P5 the hook of bp-external-secrets-stores"},
	}
	for _, c := range cases {
		tree := ppRead(t)
		f := tree[c.file]
		if f == nil {
			t.Errorf("%s: no file %s", c.name, c.file)
			continue
		}
		if n := strings.Count(string(f.Data), c.old); n != 1 {
			t.Errorf("%s: the text to replace occurs %d times in %s", c.name, n, c.file)
			continue
		}
		tree[c.file] = &fstest.MapFile{Data: []byte(strings.Replace(string(f.Data), c.old, c.new, 1))}
		got := strings.Join(spProblems(t, tree, "aws", "secondary"), "\n")
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: no finding %q; findings:\n%s", c.name, c.want, got)
		}
	}
	for name, values := range map[string]string{
		"no number": "flux2: {helmController: {container: {additionalArgs: [--x=1]}}}",
		"zero":      "flux2: {helmController: {container: {additionalArgs: [--concurrent=0]}}}",
		"twice":     "flux2: {helmController: {container: {additionalArgs: [--concurrent=4, --concurrent=9]}}}",
	} {
		if spPlaces([]byte(values)) == "" {
			t.Errorf("P6 %s: no finding", name)
		}
	}
}

// spVolume says whether an object asks for a volume of the cluster.
func spVolume(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		if fbStr(x, "kind") == "Cluster" && strings.HasPrefix(fbStr(x, "apiVersion"), "postgresql.cnpg.io/") {
			return true
		}
		for k, y := range x {
			switch k {
			case "volumeClaimTemplates", "volumeClaimTemplate", "persistentVolumeClaim":
				if y != nil {
					return true
				}
			}
			if spVolume(y) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(x, spVolume)
	}
	return false
}

// TestStoragePlaces_VolumesAreAllListed renders the chart of every release of
// the kit with the kit's values: spVolumes is exactly those that ask for a
// volume.
func TestStoragePlaces_VolumesAreAllListed(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	root := repoRoot(t)
	dirs := ftbChartDirs(t, root)
	tree := ppRead(t)
	var found []string
	unrendered := map[string]bool{}
	for _, file := range slices.Sorted(maps.Keys(tree)) {
		inKit := strings.HasPrefix(file, ppKit+"/") || strings.HasPrefix(file, ppProviders+"/")
		if !inKit || strings.HasPrefix(file, ppProviders+"/local/") || !strings.HasSuffix(file, ".yaml") {
			continue
		}
		docs, err := ppReadDocs(tree, file)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, d := range docs {
			// A patch of an overlay is a HelmRelease without a chart.
			chart := fbStr(d, "spec", "chart", "spec", "chart")
			if fbStr(d, "kind") != "HelmRelease" || chart == "" {
				continue
			}
			r := ftbRelease{Name: fbStr(d, "metadata", "name"), Chart: chart,
				ReleaseName: fbStr(d, "spec", "releaseName"), Namespace: fbStr(d, "spec", "targetNamespace")}
			r.Values, _ = ftbDig(d, "spec", "values").(map[string]any)
			from, _ := ftbDig(d, "spec", "valuesFrom").([]any)
			for _, e := range from {
				m, _ := e.(map[string]any)
				if p := fbStr(m, "targetPath"); p != "" {
					r.StandIns = append(r.StandIns, p)
				}
			}
			dir, ok := dirs[chart]
			if !ok {
				t.Errorf("%s: no chart folder for %s", r.Name, chart)
				continue
			}
			ftbChartDeps(t, helmBin, dir)
			objects, err := ftbRender(t, helmBin, dir, r, 0)
			if err != nil {
				unrendered[r.Name] = true
				if spUnrendered[r.Name] == "" {
					t.Errorf("%s: %v", r.Name, err)
				}
				continue
			}
			for _, o := range objects {
				if fbStr(o, "kind") == "PersistentVolumeClaim" || fbStr(o, "kind") != "CustomResourceDefinition" && spVolume(o) {
					t.Logf("%s: %s asks for a volume", r.Name, fbID(o))
					found = append(found, r.Name)
				}
			}
		}
	}
	for name := range spUnrendered {
		if !unrendered[name] {
			t.Errorf("%s renders, or is no release of the kit: take it out of spUnrendered", name)
		}
	}
	slices.Sort(found)
	found = slices.Compact(found)
	for _, name := range found {
		if !slices.Contains(spVolumes, name) {
			t.Errorf("%s asks for a volume and is not in spVolumes: add it, and let it wait for %s", name, spGate)
		}
	}
	for _, name := range spVolumes {
		if !slices.Contains(found, name) {
			t.Errorf("%s asks for no volume: take it out of spVolumes", name)
		}
	}
}
