package chartupgrade

// The case of bp-velero (run by platform/velero/chart/tests/
// takes-over-in-place.sh), CLD-143: one Velero chart for every cloud.
//
// Kit slot 34 (HelmRelease flux-system/bp-velero, chart bp-velero) now serves
// the cloud that slot 34a (HelmRelease flux-system/bp-velero-hcs, the fork
// bp-velero-hcs) served. Both HelmReleases are the one Helm release velero in
// namespace velero: releaseName velero, targetNamespace velero, and no
// storageNamespace, so Helm stores the release in velero. Where the fork ran,
// helm-controller (Flux 2.8.8, helm-controller v1.5.5) finds that release in
// storage and no history in bp-velero, takes it as unmanaged and UPGRADES it
// (internal/reconcile/state.go, DetermineReleaseState; atomic_release.go,
// ReleaseStatusUnmanaged: NewUpgrade). The CRDs are not in the manifest of
// either release: Helm installs crds/ once and the pre-upgrade hook
// upgrade-crds applies them, and cleanUpCRDs is false, so no upgrade and no
// uninstall deletes them. Neither release renders a Schedule.
//
// TestVeleroTakesOverInPlace renders the release a Sovereign holds before the
// change (the chart and the values of each slot at the last commit that had
// slot 34a) and the chart under test with the values of slot 34 of this
// checkout, the kit key CLOUD_OBJECT_CHECKSUM_ALGORITHM (which the slot reads
// from the ConfigMap sovereign-variables through valuesFrom) taken from the
// profile of the cloud's provider pack, and judges, for each cloud:
//   - nothing of the deployed release leaves the manifest, so Helm deletes
//     no object (no BackupStorageLocation, no Secret, no Deployment);
//   - each object of a kind the model knows converges under Helm's three-way
//     patch; the BackupStorageLocation (a custom kind: Helm sends it a JSON
//     merge patch from the deployed to the new render) is compared as
//     rendered;
//   - the one credentials Secret keeps its name and its data: no second
//     Secret and no new value;
//   - every difference between the two renders, metadata included, is one of
//     a list this case names. Where the fork ran that is the label and the
//     comment of the credentials Secret that name the fork, nothing else:
//     the pod template of the Velero Deployment (strategy Recreate, so a
//     change would stop the server) and the BackupStorageLocation stay as
//     they were. On the other cloud it is the two images that move to the
//     shared registry prefix and the checksum line, whose value CRC32 is the
//     plugin's default.
//
// TestVeleroChecksumAlgorithmTable is one table of every value the kit key can
// take, each cell either the value the BackupStorageLocation renders or the
// sentence Flux (a key the ConfigMap lacks) or the chart refuses with. Flux
// sets the key with Helm's --set parser (veleroStrval), so an empty value
// stays the empty string and the words null and true are typed.
//
// What it cannot see: the deletion of the old HelmRelease. helm-controller
// uninstalls the release of a deleted HelmRelease unless the HelmRelease is
// suspended (helmrelease_controller.go, reconcileDelete), and the kit's prune
// deletes bp-velero-hcs; on a live Sovereign it is suspended first
// (docs/ledger/plan/found/CLD-143.md). Nor the defaults the API server adds to
// a live object, nor a Sovereign whose objects were changed by hand.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const (
	veleroChart     = "platform/velero/chart"
	veleroFork      = "platform/velero-hcs/chart"
	veleroRelease   = "velero"
	veleroSlot      = "clusters/_template/bootstrap-kit/34-velero.yaml"
	veleroForkSlot  = "clusters/_template/bootstrap-kit/34a-bp-velero-hcs.yaml"
	veleroKey       = "CLOUD_OBJECT_CHECKSUM_ALGORITHM"
	veleroBSL       = "BackupStorageLocation/default"
	veleroINIObject = "Secret/velero-objectstorage-credentials"
)

// What the Secret flux-system/object-storage hands the release through
// valuesFrom: a stand-in value for each of its keys.
var veleroObjectStorage = map[string]string{
	"s3-bucket": "bucket-a", "s3-region": "region-a", "s3-endpoint": "https://objects.region-a.example.test",
	"s3-access-key": "access-a", "s3-secret-key": "secret-a",
}

// The differences between the render before and the render after, for each
// cloud; nothing else may differ.
var veleroChanges = map[string][]string{
	"huawei": {
		veleroINIObject + ` metadata.annotations.catalyst.openova.io/comment: "AWS-CLI INI shape derived from flux-system/object-storage\n(Huawei OBS S3 credentials, seeded by\ninfra/providers/huawei/cloudinit-control-plane.tftpl) via Flux\nvaluesFrom. Mounted into the velero pod at /credentials/cloud\nby the upstream chart's existingSecret path.\n", want "AWS-CLI INI shape derived from flux-system/object-storage\nvia Flux valuesFrom. Mounted into the velero pod at\n/credentials/cloud by the upstream chart's existingSecret path.\n"`,
		veleroINIObject + ` metadata.labels.catalyst.openova.io/blueprint: "bp-velero-hcs", want "bp-velero"`,
	},
	"hetzner": {
		veleroBSL + ` spec.config.checksumAlgorithm: missing, the new render holds "CRC32"`,
		`Deployment/velero spec.template.spec.containers[0].image: "docker.io/velero/velero:v1.18.0", want "harbor.openova.io/proxy-dockerhub/velero/velero:v1.18.0"`,
		`Deployment/velero spec.template.spec.initContainers[0].image: "velero/velero-plugin-for-aws:v1.14.0", want "harbor.openova.io/proxy-dockerhub/velero/velero-plugin-for-aws:v1.14.0"`,
	},
}

func TestVeleroTakesOverInPlace(t *testing.T) {
	root := needTools(t)
	before := veleroBefore(t, root)
	t.Logf("the kit before the change: commit %s", before)
	chart := veleroChartUnderTest(t, root)
	slot := veleroRead(t, filepath.Join(root, veleroSlot))
	for _, c := range []struct{ name, pack, slot, chart string }{
		{"the cloud the fork served: bp-velero-hcs to bp-velero", "huawei", veleroForkSlot, veleroFork},
		{"the other cloud: bp-velero to bp-velero", "hetzner", veleroSlot, veleroChart},
	} {
		t.Run(c.name, func(t *testing.T) {
			oldValues, version, refused := veleroValues(t, []byte(git(t, root, "show", before+":"+c.slot)), nil)
			if refused != "" {
				t.Fatal(refused)
			}
			commit := veleroReleaseCommit(t, root, before, c.chart, version)
			t.Logf("deployed: %s %s (commit %s) with the values of %s at %s", c.chart, version, commit, c.slot, before)
			deployed := render(t, withDependencies(t, extract(t, root, c.chart, commit)), veleroRelease, []string{"-f", oldValues})
			alg := veleroPackChecksum(t, root, c.pack)
			newValues, _, refused := veleroValues(t, slot, map[string]string{veleroKey: alg})
			if refused != "" {
				t.Fatal(refused)
			}
			next := render(t, chart, veleroRelease, []string{"-f", newValues})
			veleroTakeover(t, c.pack, deployed, next)
		})
	}
}

// veleroTakeover judges the upgrade of deployed (also the live objects) to next.
func veleroTakeover(t *testing.T, pack string, deployed, next map[string]Object) {
	t.Helper()
	for k := range deployed {
		if _, ok := next[k]; !ok {
			t.Errorf("%s is in the deployed release and not in the new render: Helm deletes it", k)
		}
	}
	known, custom := map[string]Object{}, map[string]Object{}
	for k, o := range next {
		if _, err := typed(o.GVK); err != nil {
			custom[k] = o
		} else {
			known[k] = o
		}
	}
	if _, ok := custom[veleroBSL]; !ok || len(custom) != 1 {
		t.Errorf("the objects of a custom kind are %v; want %s alone", veleroKeys(custom), veleroBSL)
	}
	live := map[string]Object{}
	for k := range known {
		if o, ok := deployed[k]; ok {
			live[k] = o
		}
	}
	converges(t, upgradeAll(t, live, live, known), known)

	var secrets []string
	for k := range next {
		if strings.HasPrefix(k, "Secret/") {
			secrets = append(secrets, k)
		}
	}
	if len(secrets) != 1 || secrets[0] != veleroINIObject {
		t.Errorf("the new render holds the Secrets %v; want %s alone", secrets, veleroINIObject)
	}
	for _, field := range []string{"data", "stringData"} {
		d, n := veleroField(t, deployed[veleroINIObject], field), veleroField(t, next[veleroINIObject], field)
		if !bytes.Equal(d, n) {
			t.Errorf("%s: its %s changes: %s, want %s", veleroINIObject, field, n, d)
		}
	}
	if !bytes.Contains(veleroField(t, next[veleroINIObject], "stringData"), []byte("aws_access_key_id="+veleroObjectStorage["s3-access-key"])) {
		t.Errorf("%s: its stringData does not hold the access key of flux-system/object-storage", veleroINIObject)
	}

	var got []string
	for _, k := range veleroKeys(next) {
		var d, n map[string]any
		if err := json.Unmarshal(deployed[k].JSON, &d); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(next[k].JSON, &n); err != nil {
			t.Fatal(err)
		}
		var out []string
		diff("", d, n, &out)
		for _, line := range out {
			got = append(got, k+" "+line)
		}
	}
	want := slices.Clone(veleroChanges[pack])
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("the renders before and after differ in:\n  %s\nwant exactly:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	t.Logf("%s: %d objects, the differences: %q", pack, len(next), got)
}

func TestVeleroChecksumAlgorithmTable(t *testing.T) {
	root := needTools(t)
	chart := veleroChartUnderTest(t, root)
	slot := veleroRead(t, filepath.Join(root, veleroSlot))
	key := func(v string) map[string]string { return map[string]string{veleroKey: v} }
	pack := func(p string) map[string]string { return key(veleroPackChecksum(t, root, p)) }
	accepted := `; velero-plugin-for-aws accepts only "" (no checksum), CRC32, CRC32C, SHA1 or SHA256`
	typed := ", not a string: the kit key CLOUD_OBJECT_CHECKSUM_ALGORITHM must name a checksum or be empty"
	where := "velero.configuration.backupStorageLocation[0] (default) has "
	entry := "    - kind: ConfigMap\n      name: sovereign-variables\n      valuesKey: " + veleroKey + "\n      targetPath: velero.configuration.backupStorageLocation[0].config.checksumAlgorithm\n"
	placeholder := "              checksumAlgorithm: \"\"\n"
	for _, c := range []struct {
		name    string
		keys    map[string]string // the kit keys of the ConfigMap sovereign-variables
		cut     []string          // lines deleted from the slot first
		backups bool              // false: the chart's own values, backups off
		want    string            // spec.config.checksumAlgorithm of the location rendered
		refused string            // or the whole sentence Flux or the chart refuses with
	}{
		{name: "pack hetzner", keys: pack("hetzner"), backups: true, want: "CRC32"},
		{name: "pack huawei", keys: pack("huawei"), backups: true, want: ""},
		{name: "pack local", keys: pack("local"), backups: true, want: ""},
		{name: "key absent", keys: map[string]string{}, backups: true,
			refused: "could not resolve ConfigMap chart values reference 'flux-system/sovereign-variables' with key 'CLOUD_OBJECT_CHECKSUM_ALGORITHM': key not found"},
		{name: "key empty", keys: key(""), backups: true, want: ""},
		{name: "CRC32C", keys: key("CRC32C"), backups: true, want: "CRC32C"},
		{name: "SHA1", keys: key("SHA1"), backups: true, want: "SHA1"},
		{name: "SHA256", keys: key("SHA256"), backups: true, want: "SHA256"},
		{name: "an unknown value", keys: key("MD5"), backups: true, refused: where + `config.checksumAlgorithm "MD5"` + accepted},
		{name: "lower case", keys: key("crc32"), backups: true, refused: where + `config.checksumAlgorithm "crc32"` + accepted},
		{name: "the word null", keys: key("null"), backups: true, refused: where + "config.checksumAlgorithm <nil> (invalid)" + typed},
		{name: "the word true", keys: key("true"), backups: true, refused: where + "config.checksumAlgorithm true (bool)" + typed},
		{name: "the valuesFrom entry deleted", keys: key("CRC32"), cut: []string{entry}, backups: true, want: ""},
		{name: "the valuesFrom entry and the placeholder deleted", keys: key("CRC32"), cut: []string{entry, placeholder}, backups: true,
			refused: where + "no config.checksumAlgorithm: set it from the kit key CLOUD_OBJECT_CHECKSUM_ALGORITHM (empty turns the request checksum off); without it velero-plugin-for-aws sends CRC32, which some object stores reject on every write"},
		{name: "backups off (the chart's own values)", want: "none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var args []string
			if c.backups {
				text := slot
				for _, line := range c.cut {
					text = veleroCut(t, text, line)
				}
				file, _, refused := veleroValues(t, text, c.keys)
				if refused != "" {
					if refused != c.refused {
						t.Fatalf("Flux refuses with %q; want %q", refused, c.refused)
					}
					return
				}
				args = []string{"-f", file}
			}
			out, stderr, err := veleroTemplate(chart, args)
			if c.refused != "" {
				if err == nil || !strings.Contains(stderr, ": "+c.refused+"\n") {
					t.Fatalf("helm template: %v; want the refusal %q, got:\n%s", err, c.refused, stderr)
				}
				return
			}
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, stderr)
			}
			objs, err := Parse(out)
			if err != nil {
				t.Fatal(err)
			}
			bsl, ok := objs[veleroBSL]
			if c.want == "none" {
				if ok {
					t.Fatalf("the chart's own values render %s", veleroBSL)
				}
				return
			}
			if !ok {
				t.Fatalf("no %s in the render", veleroBSL)
			}
			var b struct {
				Spec struct {
					Config map[string]*string `json:"config"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(bsl.JSON, &b); err != nil {
				t.Fatal(err)
			}
			if got := b.Spec.Config["checksumAlgorithm"]; got == nil || *got != c.want {
				t.Fatalf("spec.config.checksumAlgorithm of %s is %v; want %q", veleroBSL, got, c.want)
			}
		})
	}
}

// TestVeleroImagesAndHooks: every image of the render, hooks included, is
// pulled through the shared registry prefix (the policy harbor-proxy-pull),
// and the upgrade-crds hook Job asks for CPU and memory (the policy
// resource-requests). The values of slot 34 render the server, the plugin and
// the upgrade-crds hook; with namespace.labels set the chart also renders the
// label-namespace hook, the one reader of the kubectl image.
func TestVeleroImagesAndHooks(t *testing.T) {
	root := needTools(t)
	chart := veleroChartUnderTest(t, root)
	slot := veleroRead(t, filepath.Join(root, veleroSlot))
	file, _, refused := veleroValues(t, slot, map[string]string{veleroKey: ""})
	if refused != "" {
		t.Fatal(refused)
	}
	for _, c := range []struct {
		name   string
		args   []string
		images []string // the containers that must render, kind/name/container
	}{
		{"the values of slot 34", []string{"-f", file}, []string{
			"Deployment/velero/velero-plugin-for-aws", "Deployment/velero/velero", "Job/velero-upgrade-crds/velero"}},
		{"with namespace.labels", []string{"-f", file, "--set", "velero.namespace.labels.probe=on"}, []string{
			"Job/velero-label-namespace/label-namespace"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, stderr, err := veleroTemplate(chart, c.args)
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, stderr)
			}
			seen := map[string]bool{}
			r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(out)))
			for {
				doc, err := r.Read()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				j, err := yaml.YAMLToJSON(doc)
				if err != nil {
					t.Fatal(err)
				}
				var o struct {
					APIVersion string `json:"apiVersion"`
					Kind       string `json:"kind"`
					Metadata   struct {
						Name string `json:"name"`
					} `json:"metadata"`
				}
				if string(bytes.TrimSpace(j)) == "null" {
					continue
				}
				if err := json.Unmarshal(j, &o); err != nil {
					t.Fatal(err)
				}
				gv, err := schema.ParseGroupVersion(o.APIVersion)
				if err != nil {
					t.Fatal(err)
				}
				spec, _, err := PodSpec(Object{GVK: gv.WithKind(o.Kind), Name: o.Metadata.Name, JSON: j})
				if err != nil {
					t.Fatal(err)
				}
				if spec == nil {
					continue
				}
				for _, k := range slices.Concat(spec.InitContainers, spec.Containers) {
					id := o.Kind + "/" + o.Metadata.Name + "/" + k.Name
					seen[id] = true
					if !strings.HasPrefix(k.Image, "harbor.openova.io/proxy-") {
						t.Errorf("%s: image %s is not pulled through harbor.openova.io/proxy-*", id, k.Image)
					}
					if strings.HasPrefix(id, "Job/velero-upgrade-crds/") && (k.Resources.Requests.Cpu().IsZero() || k.Resources.Requests.Memory().IsZero()) {
						t.Errorf("%s asks for no CPU or no memory: %v", id, k.Resources.Requests)
					}
				}
			}
			for _, id := range c.images {
				if !seen[id] {
					t.Errorf("the render has no container %s; it has %v", id, slices.Sorted(maps.Keys(seen)))
				}
			}
		})
	}
}

// veleroBefore is the last commit that holds slot 34a: the parent of the
// commit that deleted it, or HEAD while the deletion is not committed.
func veleroBefore(t *testing.T, root string) string {
	t.Helper()
	if c := git(t, root, "log", "-1", "--format=%H", "--diff-filter=D", "--", veleroForkSlot); c != "" {
		return git(t, root, "rev-parse", c+"^")
	}
	if err := exec.Command("git", "-C", root, "cat-file", "-e", "HEAD:"+veleroForkSlot).Run(); err != nil { // #nosec G204 -- git on the repository of the test
		t.Fatalf("no commit deleted %s and HEAD does not hold it", veleroForkSlot)
	}
	return git(t, root, "rev-parse", "HEAD")
}

// veleroReleaseCommit is the newest commit up to before whose Chart.yaml of
// chartPath reads that version: the chart a Sovereign that ran the kit of
// before holds. releaseCommit looks from HEAD, where the fork is deleted.
func veleroReleaseCommit(t *testing.T, root, before, chartPath, version string) string {
	t.Helper()
	line := "version: " + version
	for _, c := range strings.Fields(git(t, root, "log", "--format=%H", "-S", line, before, "--", chartPath+"/Chart.yaml")) {
		if slices.Contains(strings.Split(git(t, root, "show", c+":"+chartPath+"/Chart.yaml"), "\n"), line) {
			return c
		}
	}
	t.Fatalf("no commit up to %s has %s/Chart.yaml at %s", before, chartPath, line)
	return ""
}

// veleroChartUnderTest is a copy of the chart under test with its dependency.
func veleroChartUnderTest(t *testing.T, root string) string {
	t.Helper()
	copied := filepath.Join(t.TempDir(), "chart")
	if err := os.CopyFS(copied, os.DirFS(chartUnderTest(root, veleroChart))); err != nil {
		t.Fatal(err)
	}
	return withDependencies(t, copied)
}

func veleroRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- a file of the repository
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// veleroCut deletes the one occurrence of text from the slot.
func veleroCut(t *testing.T, slot []byte, text string) []byte {
	t.Helper()
	if n := bytes.Count(slot, []byte(text)); n != 1 {
		t.Fatalf("the slot holds %q %d times, want once: the case cuts the lines of the checksum", text, n)
	}
	return bytes.Replace(slot, []byte(text), nil, 1)
}

// veleroPackChecksum is spec.objectStorage.checksumAlgorithm of the profile of
// a provider pack, the value its module writes as the kit key.
func veleroPackChecksum(t *testing.T, root, pack string) string {
	t.Helper()
	var p struct {
		Spec struct {
			ObjectStorage struct {
				ChecksumAlgorithm *string `json:"checksumAlgorithm"`
			} `json:"objectStorage"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(veleroRead(t, filepath.Join(root, "infra", "providers", pack, "profile.yaml")), &p); err != nil {
		t.Fatal(err)
	}
	if p.Spec.ObjectStorage.ChecksumAlgorithm == nil {
		t.Fatalf("the profile of the pack %s has no spec.objectStorage.checksumAlgorithm", pack)
	}
	return *p.Spec.ObjectStorage.ChecksumAlgorithm
}

// veleroValues writes the values a HelmRelease of a slot hands Helm: its
// spec.values with each valuesFrom entry at its targetPath, the keys of the
// Secret flux-system/object-storage from veleroObjectStorage and the kit keys
// of the ConfigMap flux-system/sovereign-variables from keys. It returns the
// file and the chart version the slot pins, or no file and the sentence Flux
// refuses with when keys lacks a key that an entry not marked optional reads
// (fluxcd/pkg chartutil ChartValuesFromReferences, ErrKeyNotFound).
func veleroValues(t *testing.T, slot []byte, keys map[string]string) (file, version, refused string) {
	t.Helper()
	var hr struct {
		Spec struct {
			Chart struct {
				Spec struct {
					Version string `json:"version"`
				} `json:"spec"`
			} `json:"chart"`
			Values     map[string]any `json:"values"`
			ValuesFrom []struct {
				Kind       string `json:"kind"`
				Name       string `json:"name"`
				ValuesKey  string `json:"valuesKey"`
				TargetPath string `json:"targetPath"`
				Optional   bool   `json:"optional"`
			} `json:"valuesFrom"`
		} `json:"spec"`
	}
	found := 0
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(slot)))
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		var head struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal(doc, &head); err != nil {
			t.Fatal(err)
		}
		if head.Kind == "HelmRelease" {
			found++
			if err := yaml.Unmarshal(doc, &hr); err != nil {
				t.Fatal(err)
			}
		}
	}
	if found != 1 || hr.Spec.Values == nil {
		t.Fatalf("the slot holds %d HelmReleases; want one, with values", found)
	}
	for _, f := range hr.Spec.ValuesFrom {
		var v any
		switch {
		case f.Kind == "Secret" && f.Name == "object-storage" && veleroObjectStorage[f.ValuesKey] != "":
			v = veleroObjectStorage[f.ValuesKey]
		case f.Kind == "ConfigMap" && f.Name == "sovereign-variables":
			s, ok := keys[f.ValuesKey]
			if !ok && f.Optional {
				continue
			}
			if !ok {
				return "", "", fmt.Sprintf("could not resolve ConfigMap chart values reference 'flux-system/%s' with key '%s': key not found", f.Name, f.ValuesKey)
			}
			v = veleroStrval(s)
		default:
			t.Fatalf("valuesFrom %s/%s key %s: the case knows the keys of Secret object-storage and of ConfigMap sovereign-variables", f.Kind, f.Name, f.ValuesKey)
		}
		if err := veleroSet(hr.Spec.Values, f.TargetPath, v); err != nil {
			t.Fatalf("valuesFrom targetPath %s: %v", f.TargetPath, err)
		}
	}
	b, err := json.Marshal(hr.Spec.Values)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("${")) {
		t.Fatalf("the values hold a substitution the case does not model: %s", b)
	}
	file = filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return file, hr.Spec.Chart.Spec.Version, ""
}

// veleroStrval is the value Flux sets at a valuesFrom targetPath (fluxcd/pkg
// chartutil ReplacePathValue): a value in single or double quotes is the text
// between them (Helm strvals.ParseIntoString); any other goes through Helm's
// strvals.ParseInto, which keeps an empty value as the empty string and types
// the rest (typedVal): true and false are booleans, null is nil, 0 and a
// decimal that does not start with 0 are integers, anything else a string.
func veleroStrval(v string) any {
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		return v[1 : len(v)-1]
	}
	switch {
	case v == "":
		return ""
	case strings.EqualFold(v, "true"):
		return true
	case strings.EqualFold(v, "false"):
		return false
	case strings.EqualFold(v, "null"):
		return nil
	case strings.EqualFold(v, "0"):
		return int64(0)
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && v[0] != '0' {
		return n
	}
	return v
}

var veleroStep = regexp.MustCompile(`^([^.\[\]]+)(?:\[(\d+)\])?$`)

// veleroSet writes value at a targetPath of the form a.b[0].c into values,
// into maps and list items that exist, as Flux does with valuesFrom.
func veleroSet(values map[string]any, path string, value any) error {
	steps := strings.Split(path, ".")
	cur := values
	for i, s := range steps {
		m := veleroStep.FindStringSubmatch(s)
		if m == nil {
			return fmt.Errorf("step %q is not modelled", s)
		}
		last := i == len(steps)-1
		if m[2] == "" {
			if last {
				cur[m[1]] = value
				return nil
			}
			next, ok := cur[m[1]].(map[string]any)
			if !ok {
				next = map[string]any{}
				cur[m[1]] = next
			}
			cur = next
			continue
		}
		list, ok := cur[m[1]].([]any)
		n, _ := strconv.Atoi(m[2])
		if !ok || n >= len(list) || last {
			return fmt.Errorf("%s is not a list with an item %d holding a map", m[1], n)
		}
		item, ok := list[n].(map[string]any)
		if !ok {
			return fmt.Errorf("item %d of %s is not a map", n, m[1])
		}
		cur = item
	}
	return nil
}

// veleroTemplate is helm template of the chart; an error is returned, not fatal.
func veleroTemplate(chart string, values []string) ([]byte, string, error) {
	args := append([]string{"template", veleroRelease, chart, "--namespace", veleroRelease}, values...)
	var stderr bytes.Buffer
	c := exec.Command("helm", args...) // #nosec G204 -- helm on a chart of the repository
	c.Stderr = &stderr
	out, err := c.Output()
	return out, stderr.String(), err
}

func veleroField(t *testing.T, o Object, field string) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(o.JSON, &m); err != nil {
		t.Fatal(err)
	}
	return m[field]
}

func veleroKeys(objs map[string]Object) []string {
	keys := make([]string, 0, len(objs))
	for k := range objs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
