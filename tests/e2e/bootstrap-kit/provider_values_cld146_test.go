package bootstrapkit

// CLD-146: the values of one cloud leave the shared folders.
//
// sovereign-tls. The Flux Kustomization sovereign-tls
// (clusters/_template/root/base-primary/sovereign-tls.yaml) builds the
// folder sovereign-tls of the overlay of the Sovereign's provider pack, the
// path the kit key PROVIDER_OVERLAY_PATH names, and fails closed as
// provider-pack does. No root folder patches that path. Every overlay has the
// folder; it builds the shared clusters/_template/sovereign-tls, and the
// Hetzner one adds the eight load-balancer annotations of its cloud on each
// of the two Gateways and nothing else.
//
// The storage driver. The StorageClass seaweedfs-storage of bp-seaweedfs
// takes its provisioner from the kit key CLOUD_STORAGE_DRIVER through slot
// 18. The chart has no default driver: an enabled class without a
// provisioner is refused at render, so an absent or empty key never falls
// back to one cloud's driver.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/api/types"
)

const (
	stKustomization = ppTree + "/root/base-primary/sovereign-tls.yaml"
	stShared        = ppTree + "/sovereign-tls"
	stDefault       = "./" + ppProviders + "/PROVIDER_OVERLAY_PATH-is-empty"
	sdSlot          = ppKit + "/18-seaweedfs.yaml"
	sdChart         = "platform/seaweedfs/chart"
	sdRefusal       = "has no provisioner"
)

// stPathRE is the only form of the path of sovereign-tls: the folder
// sovereign-tls of the overlay that the kit key names, with a default that
// names no folder.
var stPathRE = regexp.MustCompile(`^\$\{PROVIDER_OVERLAY_PATH:=([^}]+)\}/sovereign-tls$`)

// stRootRE matches a root folder: clusters/_template/root/<layout>-<role>,
// or root/<role> of a provider's overlay.
var stRootRE = regexp.MustCompile(`^` + ppTree + `/(root/[^/]+|providers/[^/]+/root/[^/]+)$`)

// stAdded is what the folder sovereign-tls of a pack adds to the shared
// build: the annotations of spec.infrastructure of each named Gateway. A pack
// that is not listed adds nothing.
var stAdded = map[string]map[string]map[string]any{
	"hetzner": {
		"cilium-gateway":         stHetzner("-gateway"),
		"cilium-gateway-console": stHetzner("-console-gateway"),
	},
}

// stLeftOut is what the folder sovereign-tls of a pack leaves out of the
// shared build. One given machine has no peer to mesh with, and there the
// first-boot program is the one writer of the mesh values: it writes them only
// on a kernel without WireGuard, and Flux must not take the object over.
var stLeftOut = map[string][]string{
	"given-server": {"ConfigMap flux-system/cilium-mesh-values"},
}

func stHetzner(suffix string) map[string]any {
	return map[string]any{
		"load-balancer.hetzner.cloud/name":                    "${SOVEREIGN_FQDN_SLUG:=catalyst}-${SOVEREIGN_PRIMARY_REGION:=primary}" + suffix,
		"load-balancer.hetzner.cloud/location":                "${HCLOUD_LB_LOCATION}",
		"load-balancer.hetzner.cloud/type":                    "lb11",
		"load-balancer.hetzner.cloud/use-private-ip":          "false",
		"load-balancer.hetzner.cloud/disable-private-ingress": "true",
		"load-balancer.hetzner.cloud/health-check-protocol":   "tcp",
		"load-balancer.hetzner.cloud/health-check-port":       "443",
		"load-balancer.hetzner.cloud/health-check-retries":    "3",
	}
}

func stID(d map[string]any) string {
	return fmt.Sprintf("%v %v/%v", d["kind"], ppGet(d, "metadata", "namespace"), ppGet(d, "metadata", "name"))
}

// stPacks are the overlays of a tree: the folders under
// clusters/_template/providers that hold the mark overlay-check.
func stPacks(tree fstest.MapFS) []string {
	var packs []string
	for name := range tree {
		if m := regexp.MustCompile(`^` + ppProviders + `/([^/]+)/overlay-check/kustomization\.yaml$`).FindStringSubmatch(name); m != nil {
			packs = append(packs, m[1])
		}
	}
	sort.Strings(packs)
	return packs
}

// stPathProblems holds the rules of the path of sovereign-tls on a tree: the
// form of the base file, its default, and the path each root folder renders.
func stPathProblems(t *testing.T, tree fstest.MapFS) []string {
	t.Helper()
	var problems []string
	f, ok := tree[stKustomization]
	if !ok {
		return []string{stKustomization + " does not exist"}
	}
	docs, err := ppDocs(f.Data)
	if err != nil || len(docs) != 1 {
		return []string{fmt.Sprintf("%s: %d documents, %v", stKustomization, len(docs), err)}
	}
	spec := fmt.Sprint(ppGet(docs[0], "spec", "path"))
	m := stPathRE.FindStringSubmatch(spec)
	switch {
	case m == nil:
		problems = append(problems, fmt.Sprintf("the path of sovereign-tls is %q: not ${PROVIDER_OVERLAY_PATH:=<default>}/sovereign-tls", spec))
	case m[1] != stDefault:
		problems = append(problems, fmt.Sprintf("the default of the path of sovereign-tls is %q: not %q", m[1], stDefault))
	}
	if _, err := ppFluxBuild(ppMem(t, tree), stDefault+"/sovereign-tls", nil, types.LoadRestrictionsNone); err == nil || !strings.Contains(err.Error(), "PROVIDER_OVERLAY_PATH-is-empty") {
		problems = append(problems, fmt.Sprintf("with the key empty or unset sovereign-tls builds (%v): it must fail and name the default folder", err))
	}
	var roots []string
	for name := range tree {
		if dir := path.Dir(name); path.Base(name) == "kustomization.yaml" && stRootRE.MatchString(dir) {
			roots = append(roots, dir)
		}
	}
	sort.Strings(roots)
	if len(roots) < 2 {
		problems = append(problems, fmt.Sprintf("%d root folders found", len(roots)))
	}
	for _, dir := range roots {
		built, err := ppFluxBuild(ppMem(t, tree), "./"+dir, nil, types.LoadRestrictionsNone)
		if err != nil {
			problems = append(problems, fmt.Sprintf("the root %s: %v", dir, err))
			continue
		}
		found := false
		for _, d := range built {
			if stID(d) != "Kustomization flux-system/sovereign-tls" {
				continue
			}
			found = true
			if got := fmt.Sprint(ppGet(d, "spec", "path")); got != spec {
				problems = append(problems, fmt.Sprintf("the root %s gives sovereign-tls the path %q, not the path of %s", dir, got, stKustomization))
			}
		}
		if !found {
			problems = append(problems, fmt.Sprintf("the root %s holds no Kustomization sovereign-tls", dir))
		}
	}
	return problems
}

// stOverlayProblems builds the folder sovereign-tls of every overlay of a
// tree, as Flux builds the path once the key names that overlay, and
// compares it with the shared folder.
func stOverlayProblems(t *testing.T, tree fstest.MapFS) []string {
	t.Helper()
	var problems []string
	shared, err := ppFluxBuild(ppMem(t, tree), "./"+stShared, nil, types.LoadRestrictionsNone)
	if err != nil || len(shared) == 0 {
		return []string{fmt.Sprintf("the shared folder %s: %d objects, %v", stShared, len(shared), err)}
	}
	want := map[string]map[string]any{}
	for _, d := range shared {
		want[stID(d)] = d
	}
	packs := stPacks(tree)
	if len(packs) == 0 {
		return []string{"no overlay in the tree"}
	}
	for _, pack := range packs {
		dir := "./" + ppProviders + "/" + pack + "/sovereign-tls"
		got, err := ppFluxBuild(ppMem(t, tree), dir, nil, types.LoadRestrictionsNone)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", pack, err))
			continue
		}
		if len(got) != len(shared)-len(stLeftOut[pack]) {
			problems = append(problems, fmt.Sprintf("%s: %d objects, the shared folder %d", pack, len(got), len(shared)))
		}
		for _, id := range stLeftOut[pack] {
			if want[id] == nil {
				problems = append(problems, fmt.Sprintf("%s: %s is left out, but the shared folder does not hold it", pack, id))
			}
		}
		added := stAdded[pack]
		for _, d := range got {
			id := stID(d)
			base, ok := want[id]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s: %s is not in the shared folder", pack, id))
				continue
			}
			if slices.Contains(stLeftOut[pack], id) {
				problems = append(problems, fmt.Sprintf("%s: %s is there, the pack must leave it out", pack, id))
				continue
			}
			ann, ok := added[fmt.Sprint(ppGet(d, "metadata", "name"))]
			if d["kind"] == "Gateway" && ok {
				if !reflect.DeepEqual(ppGet(d, "spec", "infrastructure", "annotations"), ann) {
					problems = append(problems, fmt.Sprintf("%s: %s has the annotations %v, want %v", pack, id, ppGet(d, "spec", "infrastructure", "annotations"), ann))
				}
				d = stWithout(d)
			}
			if !reflect.DeepEqual(d, base) {
				problems = append(problems, fmt.Sprintf("%s: %s differs from the shared folder", pack, id))
			}
		}
	}
	sort.Strings(problems)
	return problems
}

// stWithout is a copy of a Gateway without the annotations of
// spec.infrastructure, and without spec.infrastructure when nothing else is
// left in it.
func stWithout(d map[string]any) map[string]any {
	b, _ := yaml.Marshal(d)
	var c map[string]any
	_ = yaml.Unmarshal(b, &c)
	spec, _ := c["spec"].(map[string]any)
	if infra, ok := spec["infrastructure"].(map[string]any); ok {
		delete(infra, "annotations")
		if len(infra) == 0 {
			delete(spec, "infrastructure")
		}
	}
	return c
}

// stChanged is a copy of tree with one file replaced (data nil: removed).
func stChanged(tree fstest.MapFS, name string, data []byte) fstest.MapFS {
	out := fstest.MapFS{}
	for k, v := range tree {
		out[k] = v
	}
	if data == nil {
		delete(out, name)
	} else {
		out[name] = &fstest.MapFile{Data: data}
	}
	return out
}

// TestProviderValues_SovereignTLSPathIsTheOverlayFolder: the rules of the
// path hold on the repository, and each fails on a tree changed the wrong
// way.
func TestProviderValues_SovereignTLSPathIsTheOverlayFolder(t *testing.T) {
	tree := ppRead(t)
	if p := stPathProblems(t, tree); len(p) != 0 {
		t.Errorf("the repository:\n  %s", strings.Join(p, "\n  "))
	}
	base := string(tree[stKustomization].Data)
	line := "  path: ${PROVIDER_OVERLAY_PATH:=" + stDefault + "}/sovereign-tls\n"
	if !strings.Contains(base, line) {
		t.Fatalf("%s holds no line %q", stKustomization, line)
	}
	root := ppProviders + "/hetzner/root/primary/kustomization.yaml"
	patch := "  - patch: '{apiVersion: kustomize.toolkit.fluxcd.io/v1, kind: Kustomization, metadata: {name: sovereign-tls, namespace: flux-system}, spec: {path: ./" + stShared + "}}'\n"
	wrong := map[string]struct {
		file, text, want string
	}{
		"the shared folder":            {stKustomization, strings.Replace(base, line, "  path: ./"+stShared+"\n", 1), "not ${PROVIDER_OVERLAY_PATH"},
		"a default that is a folder":   {stKustomization, strings.Replace(base, line, "  path: ${PROVIDER_OVERLAY_PATH:=./"+ppProviders+"/huawei}/sovereign-tls\n", 1), "the default of the path"},
		"a root that patches the path": {root, string(tree[root].Data) + patch, "the root " + path.Dir(root) + " gives sovereign-tls the path"},
	}
	for name, c := range wrong {
		p := strings.Join(stPathProblems(t, stChanged(tree, c.file, []byte(c.text))), "\n")
		if !strings.Contains(p, c.want) {
			t.Errorf("%s: problems %q; want one naming %q", name, p, c.want)
		}
	}
}

// TestProviderValues_SovereignTLSOverlaysBuildTheSharedFolder: every overlay
// has the folder sovereign-tls; it builds the shared folder, the Hetzner one
// with the annotations of its cloud on the two Gateways; each rule fails on a
// tree changed the wrong way.
func TestProviderValues_SovereignTLSOverlaysBuildTheSharedFolder(t *testing.T) {
	tree := ppRead(t)
	// The cases below change these three overlays; a further pack is judged
	// by stOverlayProblems like them.
	if got := "," + strings.Join(stPacks(tree), ",") + ","; !strings.Contains(got, ",hetzner,") || !strings.Contains(got, ",huawei,") || !strings.Contains(got, ",local,") {
		t.Errorf("the overlays are %q; the cases below need hetzner, huawei and local", got)
	}
	if p := stOverlayProblems(t, tree); len(p) != 0 {
		t.Errorf("the repository:\n  %s", strings.Join(p, "\n  "))
	}
	hz := ppProviders + "/hetzner/sovereign-tls/kustomization.yaml"
	hw := ppProviders + "/huawei/sovereign-tls/kustomization.yaml"
	text := string(tree[hz].Data)
	retries := "            load-balancer.hetzner.cloud/health-check-retries: \"3\"\n"
	if strings.Count(text, retries) != 2 {
		t.Fatalf("%s: the line %q is not there twice", hz, retries)
	}
	extra := "patches:\n  - patch: '{apiVersion: v1, kind: ConfigMap, metadata: {name: cilium-mesh-values, namespace: flux-system}, data: {x: y}}'\n"
	wrong := map[string]struct {
		file string
		data []byte
		want string
	}{
		"an overlay without the folder": {ppProviders + "/local/sovereign-tls/kustomization.yaml", nil, "local:"},
		"an annotation less":            {hz, []byte(strings.Replace(text, retries, "", 1)), "hetzner: Gateway kube-system/cilium-gateway has the annotations"},
		"a patch on a shared pack":      {hw, append(append([]byte{}, tree[hw].Data...), extra...), "huawei: "},
		"a resource of its own":         {hw, []byte(strings.Replace(string(tree[hw].Data), "  - ../../../sovereign-tls\n", "  - ../../../sovereign-tls\n  - ../../../bootstrap-kit/18-seaweedfs.yaml\n", 1)), "is not in the shared folder"},
	}
	for name, c := range wrong {
		p := strings.Join(stOverlayProblems(t, stChanged(tree, c.file, c.data)), "\n")
		if !strings.Contains(p, c.want) {
			t.Errorf("%s: problems %q; want one naming %q", name, p, c.want)
		}
	}
}

// sdSubstitute substitutes text as the postBuild of Flux does (envsubst):
// ${NAME} is the value, the empty text when unset; ${NAME:=d} and ${NAME:-d}
// are the value when it is not empty, else d.
func sdSubstitute(t *testing.T, text string, vars map[string]string) string {
	t.Helper()
	re := regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:[-=]([^}]*))?\}`)
	out := re.ReplaceAllStringFunc(text, func(s string) string {
		m := re.FindStringSubmatch(s)
		if v := vars[m[1]]; v != "" || m[2] == "" {
			return v
		}
		return m[3]
	})
	if strings.Contains(out, "${") {
		t.Fatalf("a substitution form the test does not know is left: %s", out)
	}
	return out
}

// sdSlotValues are the values of the release bp-seaweedfs of slot 18 once
// Flux has substituted them with vars.
func sdSlotValues(t *testing.T, vars map[string]string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(sdSlot)))
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range regexp.MustCompile(`(?m)^---[ \t]*$`).Split(string(b), -1) {
		var d map[string]any
		if err := yaml.Unmarshal([]byte(part), &d); err != nil || d == nil || stID(d) != "HelmRelease flux-system/bp-seaweedfs" {
			continue
		}
		if err := yaml.Unmarshal([]byte(sdSubstitute(t, part, vars)), &d); err != nil {
			t.Fatal(err)
		}
		v, _ := ppGet(d, "spec", "values").(map[string]any)
		return v
	}
	t.Fatalf("%s holds no HelmRelease flux-system/bp-seaweedfs", sdSlot)
	return nil
}

// sdRender renders the chart with values (nil: its own values only) and
// returns the StorageClasses, or the error of helm.
func sdRender(t *testing.T, helmBin string, values map[string]any) ([]map[string]any, error) {
	t.Helper()
	args := []string{"template", "seaweedfs", filepath.Join(repoRoot(t), filepath.FromSlash(sdChart)), "--namespace", "seaweedfs"}
	if values != nil {
		b, err := yaml.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(f, b, 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-f", f)
	}
	cmd := exec.Command(helmBin, args...) //nolint:gosec // helm on PATH or HELM_BIN, arguments fixed by the test
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%v: %s", err, errOut.String())
	}
	docs, err := ppDocs(out.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	var classes []map[string]any
	for _, d := range docs {
		if d["kind"] == "StorageClass" {
			classes = append(classes, d)
		}
	}
	return classes, nil
}

// sdOutcome is what a render gives, in one line: "refused", "none", or the
// name and provisioner of each StorageClass.
func sdOutcome(classes []map[string]any, err error) string {
	if err != nil {
		if strings.Contains(err.Error(), sdRefusal) {
			return "refused"
		}
		return "error: " + err.Error()
	}
	if len(classes) == 0 {
		return "none"
	}
	var out []string
	for _, c := range classes {
		out = append(out, fmt.Sprintf("%v=%v", ppGet(c, "metadata", "name"), c["provisioner"]))
	}
	return strings.Join(out, " ")
}

func sdHelm(t *testing.T) string {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Fatalf("helm not on PATH (%v): the chart cannot be rendered", err)
	}
	return helmBin
}

// TestProviderValues_StorageClassRuleOfTheChart: every combination of the
// two inputs of one entry of seaweedfsOverlay.storageClasses, and the
// chart's own values.
func TestProviderValues_StorageClassRuleOfTheChart(t *testing.T) {
	helmBin := sdHelm(t)
	if got := sdOutcome(sdRender(t, helmBin, nil)); got != "none" {
		t.Errorf("the chart's own values: %s; want none (no class, no driver of any cloud, and the default render passes)", got)
	}
	enabled := map[string]any{"absent": nil, "true": true, "false": false}
	provisioner := map[string]any{"absent": nil, "empty": "", "set": "csi.example.test"}
	want := map[string]string{
		"true absent": "refused", "true empty": "refused", "true set": "x=csi.example.test",
		"false absent": "none", "false empty": "none", "false set": "none",
		"absent absent": "none", "absent empty": "none", "absent set": "none",
	}
	for en, ev := range enabled {
		for pn, pv := range provisioner {
			entry := map[string]any{"name": "x"}
			if ev != nil {
				entry["enabled"] = ev
			}
			if pv != nil {
				entry["provisioner"] = pv
			}
			got := sdOutcome(sdRender(t, helmBin, map[string]any{"seaweedfsOverlay": map[string]any{"storageClasses": []any{entry}}}))
			if got != want[en+" "+pn] {
				t.Errorf("enabled %s, provisioner %s: %s; want %s", en, pn, got, want[en+" "+pn])
			}
		}
	}
}

// TestProviderValues_StorageDriverFromTheKitKey: slot 18 as Flux substitutes
// it, with the kit key CLOUD_STORAGE_DRIVER of every provider pack (its
// profile's spec.storage.driver, which rule 16 of
// scripts/check-provider-contract.sh holds equal to the key each pack
// writes), absent, empty and unknown.
func TestProviderValues_StorageDriverFromTheKitKey(t *testing.T) {
	helmBin := sdHelm(t)
	profiles, err := filepath.Glob(filepath.Join(repoRoot(t), "infra", "providers", "*", "profile.yaml"))
	if err != nil || len(profiles) == 0 {
		t.Fatalf("no profile under infra/providers (%v)", err)
	}
	type cell struct {
		vars map[string]string
		want string
	}
	cells := map[string]cell{
		"absent":  {map[string]string{}, "refused"},
		"empty":   {map[string]string{"CLOUD_STORAGE_DRIVER": ""}, "refused"},
		"unknown": {map[string]string{"CLOUD_STORAGE_DRIVER": "other.example.test"}, "seaweedfs-storage=other.example.test"},
	}
	for _, p := range profiles {
		b, err := os.ReadFile(filepath.Clean(p))
		if err != nil {
			t.Fatal(err)
		}
		var prof struct {
			Spec struct {
				Storage struct {
					Driver string `yaml:"driver"`
				} `yaml:"storage"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal(b, &prof); err != nil || prof.Spec.Storage.Driver == "" {
			t.Fatalf("%s: no spec.storage.driver (%v)", p, err)
		}
		pack := filepath.Base(filepath.Dir(p))
		cells["pack "+pack] = cell{map[string]string{"CLOUD_STORAGE_DRIVER": prof.Spec.Storage.Driver}, "seaweedfs-storage=" + prof.Spec.Storage.Driver}
	}
	for name, c := range cells {
		classes, err := sdRender(t, helmBin, sdSlotValues(t, c.vars))
		if got := sdOutcome(classes, err); got != c.want {
			t.Errorf("CLOUD_STORAGE_DRIVER %s: %s; want %s", name, got, c.want)
			continue
		}
		for _, sc := range classes {
			for k, v := range map[string]any{"reclaimPolicy": "Delete", "volumeBindingMode": "WaitForFirstConsumer", "allowVolumeExpansion": true} {
				if sc[k] != v {
					t.Errorf("CLOUD_STORAGE_DRIVER %s: %s is %v, want %v", name, k, sc[k], v)
				}
			}
			if l := ppGet(sc, "metadata", "labels", "catalyst.openova.io/storage-tier"); l != "warm" {
				t.Errorf("CLOUD_STORAGE_DRIVER %s: the tier is %v, want warm", name, l)
			}
		}
	}
}
