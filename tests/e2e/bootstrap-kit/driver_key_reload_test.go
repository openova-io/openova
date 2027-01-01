package bootstrapkit

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The hand-over and each rotation of the cloud key write the next key into
// flux-system/cloud-credentials and wait until every bring-up driver runs on
// it before the old key is revoked (core/cmd/sovereign-ops/internal/bringup).
// A driver that reads the key once at start moves only when Reloader rolls it,
// and Reloader rolls only a workload that carries the annotation naming the
// Secret it reads. TestDriverSlots_ReloadEveryKeyReader renders every release
// part of every provider overlay as helm-controller installs it (helm template,
// then the release's postRenderers) with each value it lifts from
// cloud-credentials set to a marker, finds every Secret that holds a marker and
// every Deployment, DaemonSet and StatefulSet whose Pods read such a Secret,
// and requires each to carry secret.reloader.stakater.com/reload naming it.

const drvReload = "secret.reloader.stakater.com/reload"

// drvRelease is one release part of a provider overlay, rendered.
type drvRelease struct {
	slot, name, ns, chart string
	values         map[string]any
	renders        []map[string]any
	markers        []string
}

// drvVars are the substitutes of the kit's variables the driver slots read, as
// a first boot writes them (any value of the form renders).
var drvVars = map[string]string{
	"CLOUD_API_INSECURE_TLS": "false", "CLOUD_API_DOMAIN": "cloud.example", "CLOUD_AUTH_URL": "https://iam.cloud.example/v3",
	"SOVEREIGN_FQDN": "t1.omani.works", "SOVEREIGN_FQDN_SLUG": "t1", "SOVEREIGN_DEPLOYMENT_ID": "dep-1",
	"SOVEREIGN_REGION_KEY": "r1-rtz-prod", "SOVEREIGN_PRIMARY_REGION": "r1-rtz-prod",
}

var drvTFKey = regexp.MustCompile(`^\s*"?([A-Za-z0-9._-]+)"?\s*[:=]\s*"?\$\{var\.([a-z0-9_]+)\}"?\s*$`)

// drvCredentialKeys are the keys of cloud-credentials that hold the cloud key
// of pack: the pack's main.tf writes each from a variable that is a credential
// field of the pack's profile.yaml (the mapping ownership-pivot records).
func drvCredentialKeys(t *testing.T, root, pack string) map[string]bool {
	t.Helper()
	dir := filepath.Join(root, "infra", "providers", pack)
	prof, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "profile.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]bool{}
	for _, f := range k86List(k86Get(k86Docs(t, prof)[0], "spec", "credentials", "fields")) {
		fields[k86Str(k86Get(f, "key"))] = true
	}
	tf, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "main.tf")))
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, l := range strings.Split(string(tf), "\n") {
		if m := drvTFKey.FindStringSubmatch(l); m != nil && (fields[m[2]] || fields[strings.TrimPrefix(m[2], pack+"_")]) {
			keys[m[1]] = true
		}
	}
	return keys
}

// drvReleases are the release parts the overlay of pack lists, after the
// kit's substitution, each with the values it lifts from the cloud key's keys
// of cloud-credentials set to a marker of its own.
func drvReleases(t *testing.T, root, pack string) []drvRelease {
	t.Helper()
	creds := drvCredentialKeys(t, root, pack)
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(root, ppProviders, pack, "kustomization.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	var k struct {
		Resources []string `json:"resources"`
	}
	if docs := k86Docs(t, raw); len(docs) == 1 {
		b, _ := json.Marshal(docs[0])
		_ = json.Unmarshal(b, &k)
	}
	var out []drvRelease
	for _, res := range k.Resources {
		file, ok := strings.CutPrefix(res, "../../bootstrap-kit/")
		if !ok {
			continue
		}
		slot, err := os.ReadFile(filepath.Clean(filepath.Join(root, ppKit, file)))
		if err != nil {
			t.Fatal(err)
		}
		text, err := hccSubstitute(string(slot), drvVars)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		docs := k86Docs(t, []byte(text))
		if len(docs) != 1 || docs[0]["kind"] != "HelmRelease" {
			t.Fatalf("%s: a release part is one HelmRelease", file)
		}
		hr := docs[0]
		r := drvRelease{slot: file, name: k86Str(k86Get(hr, "spec", "releaseName")), ns: k86Str(k86Get(hr, "spec", "targetNamespace")), values: map[string]any{}}
		if v, ok := k86Get(hr, "spec", "values").(map[string]any); ok {
			r.values = v
		}
		for _, vf := range k86List(k86Get(hr, "spec", "valuesFrom")) {
			if k86Str(k86Get(vf, "kind")) != "Secret" || k86Str(k86Get(vf, "name")) != "cloud-credentials" {
				continue
			}
			if !creds[k86Str(k86Get(vf, "valuesKey"))] {
				// A value of the Secret that is no part of the key (a region, a name).
				drvSet(r.values, strings.Split(k86Str(k86Get(vf, "targetPath")), "."), "value-"+k86Str(k86Get(vf, "valuesKey")))
				continue
			}
			marker := "marker-" + pack + "-" + k86Str(k86Get(vf, "valuesKey")) + "-0f3a9c"
			drvSet(r.values, strings.Split(k86Str(k86Get(vf, "targetPath")), "."), marker)
			r.markers = append(r.markers, marker)
		}
		for _, pr := range k86List(k86Get(hr, "spec", "postRenderers")) {
			if kz, ok := k86Get(pr, "kustomize").(map[string]any); ok {
				r.renders = append(r.renders, kz)
			}
		}
		r.chart = k86Str(k86Get(hr, "spec", "chart", "spec", "chart"))
		out = append(out, r)
	}
	return out
}

func drvSet(m map[string]any, path []string, v string) {
	for _, p := range path[:len(path)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	m[path[len(path)-1]] = v
}

// drvRender is the release as helm-controller installs it: helm template of
// the chart of the tree, then its postRenderers.
func drvRender(t *testing.T, helmBin, root string, r drvRelease, chart string) []map[string]any {
	t.Helper()
	dir := filepath.Join(root, "platform", strings.TrimPrefix(chart, "bp-"), "chart")
	k86Deps(t, helmBin, dir)
	b, err := json.Marshal(r.values)
	if err != nil {
		t.Fatal(err)
	}
	vfile := filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(vfile, b, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(helmBin, "template", r.name, dir, "--namespace", r.ns, "-f", vfile, "--kube-version", kubeVersion(t), "--skip-schema-validation") //nolint:gosec // G204: the helm of the job, the chart of the tree
	out, err := cmd.Output()
	if err != nil {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		t.Fatalf("%s: helm template %s: %v\n%s", r.slot, r.name, err, stderr)
	}
	var manifest []map[string]any
	for _, o := range k86Docs(t, out) {
		if k86Str(k86Get(o, "metadata", "annotations", "helm.sh/hook")) == "" {
			manifest = append(manifest, o)
		}
	}
	objs, err := k86PostRender(t, manifest, r.renders)
	if err != nil {
		t.Fatalf("%s: the postRenderers fail: %v", r.slot, err)
	}
	return objs
}

// drvKeySecrets are the Secrets of objs that hold a marker.
func drvKeySecrets(objs []map[string]any, markers []string) map[string]bool {
	out := map[string]bool{}
	for _, o := range objs {
		if o["kind"] != "Secret" {
			continue
		}
		var text strings.Builder
		for _, field := range []string{"data", "stringData"} {
			if m, ok := o[field].(map[string]any); ok {
				for _, v := range m {
					s := k86Str(v)
					text.WriteString(s + "\n")
					if field == "data" {
						if d, err := base64.StdEncoding.DecodeString(s); err == nil {
							text.Write(d)
						}
					}
				}
			}
		}
		for _, mk := range markers {
			if strings.Contains(text.String(), mk) {
				out[k86Str(k86Get(o, "metadata", "name"))] = true
			}
		}
	}
	return out
}

// drvReads are the Secrets of keys the pod spec reads: as a volume, a
// projected source, an environment value or an environment source.
func drvReads(spec any, keys map[string]bool) []string {
	set := map[string]bool{}
	for _, v := range k86List(k86Get(spec, "volumes")) {
		set[k86Str(k86Get(v, "secret", "secretName"))] = true
		for _, src := range k86List(k86Get(v, "projected", "sources")) {
			set[k86Str(k86Get(src, "secret", "name"))] = true
		}
	}
	for _, kind := range []string{"containers", "initContainers"} {
		for _, c := range k86List(k86Get(spec, kind)) {
			for _, e := range k86List(k86Get(c, "env")) {
				set[k86Str(k86Get(e, "valueFrom", "secretKeyRef", "name"))] = true
			}
			for _, e := range k86List(k86Get(c, "envFrom")) {
				set[k86Str(k86Get(e, "secretRef", "name"))] = true
			}
		}
	}
	var out []string
	for s := range set {
		if keys[s] {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// drvMissing names each workload of objs that reads a key Secret and lacks
// the reload annotation naming it, and counts the workloads that read one.
func drvMissing(slot string, objs []map[string]any, keys map[string]bool) (missing []string, readers int) {
	for _, o := range objs {
		kind := k86Str(o["kind"])
		if kind != "Deployment" && kind != "DaemonSet" && kind != "StatefulSet" {
			continue
		}
		reads := drvReads(k86Get(o, "spec", "template", "spec"), keys)
		if len(reads) == 0 {
			continue
		}
		readers++
		named := map[string]bool{}
		for _, s := range strings.Split(k86Str(k86Get(o, "metadata", "annotations", drvReload)), ",") {
			named[strings.TrimSpace(s)] = true
		}
		for _, s := range reads {
			if !named[s] {
				missing = append(missing, slot+": "+kind+" "+k86Str(k86Get(o, "metadata", "name"))+" reads the key Secret "+s+" and carries no "+drvReload+" naming it")
			}
		}
	}
	return missing, readers
}

func TestDriverSlots_ReloadEveryKeyReader(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	root := repoRoot(t)
	packs, err := filepath.Glob(filepath.Join(root, ppProviders, "*", "kustomization.yaml"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("no provider overlay: %v", err)
	}
	for _, p := range packs {
		pack := filepath.Base(filepath.Dir(p))
		t.Run(pack, func(t *testing.T) {
			total, keyed := 0, 0
			for _, r := range drvReleases(t, root, pack) {
				if len(r.markers) == 0 {
					continue
				}
				keyed++
				objs := drvRender(t, helmBin, root, r, r.chart)
				missing, readers := drvMissing(r.slot, objs, drvKeySecrets(objs, r.markers))
				for _, m := range missing {
					t.Error(m)
				}
				total += readers
			}
			t.Logf("provider %s: %d workloads read the cloud key in %d release parts", pack, total, keyed)
			if keyed > 0 && total == 0 {
				t.Errorf("provider %s: %d release parts lift cloud-credentials and no workload reads a Secret they render: the test reads nothing", pack, keyed)
			}
		})
	}
}
