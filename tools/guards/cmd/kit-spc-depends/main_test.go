package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/tools/guards/internal/kitunits"
	"github.com/openova-io/openova/tools/guards/internal/kubeversion"
)

// ---------------------------------------------------------------- the verdict, without tools

const driverID = "flux-system/bp-secrets-store-csi"

func rel(file, name, chart string, deps []string, kinds ...string) release {
	return release{file: file, name: name, namespace: "flux-system", chart: chart, deps: deps, kinds: kinds}
}

func goodKit() []release {
	return []release{
		rel("08-store.yaml", "bp-store", "bp-store", []string{"flux-system/bp-base"}),
		rel("01-base.yaml", "bp-base", "bp-base", nil),
		rel("15b-driver.yaml", "bp-secrets-store-csi", driverChart, []string{"flux-system/bp-store"}),
		rel("25-app.yaml", "bp-app", "bp-app", []string{driverID}, "app/app-sso"),
		rel("30-quiet.yaml", "bp-quiet", "bp-quiet", nil),
	}
}

func judged(t *testing.T, rels []release) ([]string, []string, int) {
	t.Helper()
	return verdict("kit K (pack p, primary)", rels, nil)
}

func TestVerdictHolds(t *testing.T) {
	notes, findings, users := judged(t, goodKit())
	if len(findings) != 0 || users != 1 || len(notes) != 1 {
		t.Fatalf("findings %q, users %d, notes %q; want none, 1, 1", findings, users, notes)
	}
	want := "kit-spc-depends: ok kit K (pack p, primary): flux-system/bp-app (25-app.yaml, chart bp-app) renders SecretProviderClass app/app-sso, and waits for flux-system/bp-secrets-store-csi"
	if notes[0] != want {
		t.Fatalf("note %q, want %q", notes[0], want)
	}
}

func oneFinding(t *testing.T, rels []release, want string) {
	t.Helper()
	_, findings, _ := judged(t, rels)
	if len(findings) != 1 || !strings.Contains(findings[0], want) {
		t.Fatalf("findings %q, want exactly one that holds %q", findings, want)
	}
}

func TestVerdictNoEdge(t *testing.T) {
	k := goodKit()
	k[3].deps = []string{"flux-system/bp-quiet"}
	oneFinding(t, k, "flux-system/bp-app (25-app.yaml, chart bp-app) renders SecretProviderClass app/app-sso, and its spec.dependsOn does not name flux-system/bp-secrets-store-csi (15b-driver.yaml)")
}

func TestVerdictEdgeInAnotherNamespace(t *testing.T) {
	k := goodKit()
	k[3].deps = []string{"other/bp-secrets-store-csi"}
	oneFinding(t, k, "does not name flux-system/bp-secrets-store-csi")
}

func TestVerdictNoDriver(t *testing.T) {
	k := append(goodKit()[:2], goodKit()[3:]...)
	oneFinding(t, k, "renders SecretProviderClass app/app-sso, and the kit holds no release of chart bp-secrets-store-csi that is not suspended")
}

func TestVerdictSuspendedDriver(t *testing.T) {
	k := goodKit()
	k[2].suspended = true
	oneFinding(t, k, "the kit holds no release of chart bp-secrets-store-csi that is not suspended")
}

func TestVerdictDriverDependencyMissing(t *testing.T) {
	k := goodKit()[1:] // no bp-store
	oneFinding(t, k, "the driver's release flux-system/bp-secrets-store-csi (15b-driver.yaml) depends on flux-system/bp-store (through flux-system/bp-secrets-store-csi), which neither the kit nor the pack's overlay holds")
}

func TestVerdictDriverIndirectDependencyMissing(t *testing.T) {
	k := append(goodKit()[:1], goodKit()[2:]...) // no bp-base, which bp-store needs
	oneFinding(t, k, "depends on flux-system/bp-base (through flux-system/bp-store), which neither the kit nor the pack's overlay holds")
}

func TestVerdictDriverDependencySuspended(t *testing.T) {
	k := goodKit()
	k[1].suspended = true
	oneFinding(t, k, "depends on flux-system/bp-base (01-base.yaml, through flux-system/bp-store), which is suspended here")
}

func TestVerdictCycle(t *testing.T) {
	k := goodKit()
	k[0].kinds = []string{"store/store-spc"}
	oneFinding(t, k, "flux-system/bp-store (08-store.yaml, chart bp-store) renders SecretProviderClass store/store-spc, and the driver's release flux-system/bp-secrets-store-csi depends on it: an edge to the driver would be a cycle")
}

func TestVerdictTwoDrivers(t *testing.T) {
	k := append(goodKit(), rel("15c-driver.yaml", "bp-other-driver", driverChart, nil))
	oneFinding(t, k, "2 releases of chart bp-secrets-store-csi")
}

func TestVerdictSuspendedUserNotJudged(t *testing.T) {
	k := goodKit()
	k[3].deps, k[3].suspended = nil, true
	if _, findings, users := judged(t, k); len(findings) != 0 || users != 0 {
		t.Fatalf("findings %q, users %d; a suspended release installs nothing", findings, users)
	}
}

// ---------------------------------------------------------------- the packs and the units, without tools

// ---------------------------------------------------------------- the raw objects, without tools

func rawOf(kind, grp, id string) raw { return raw{file: "86-x.yaml", group: grp, kind: kind, id: id} }

func rawJudged(rels []release, raws ...raw) (string, []string) {
	return rawVerdict("kit K (pack p, primary)", rels, raws)
}

func oneRawFinding(t *testing.T, rels []release, o raw, want string) {
	t.Helper()
	note, findings := rawJudged(rels, o)
	if note != "" || len(findings) != 1 || !strings.Contains(findings[0], want) {
		t.Fatalf("note %q, findings %q; want no note and exactly one finding that holds %q", note, findings, want)
	}
}

func noRawFinding(t *testing.T, rels []release, raws ...raw) {
	t.Helper()
	note, findings := rawJudged(rels, raws...)
	if len(findings) != 0 || note == "" {
		t.Fatalf("note %q, findings %q; want a note and no finding", note, findings)
	}
}

func TestRawCoreKindsHold(t *testing.T) {
	note, findings := rawJudged(goodKit(), rawOf("Namespace", "", "ate-system"), rawOf("ConfigMap", "", "ate-system/cfg"))
	want := "kit-spc-depends: ok kit K (pack p, primary): 2 raw object(s) beside the releases, none of a kind that only a release of the kit installs (1 kind(s) its releases install)"
	if len(findings) != 0 || note != want {
		t.Fatalf("note %q, findings %q; want %q and none", note, findings, want)
	}
}

// The fault of slot 86 (an audit of 22 December): a SecretProviderClass in
// the kit beside the driver's release.
func TestRawSecretProviderClass(t *testing.T) {
	oneRawFinding(t, goodKit(), rawOf(kindName, kindGroup, "ate-system/pools"),
		"kit-spc-depends: FINDING kit K (pack p, primary): 86-x.yaml holds the object SecretProviderClass ate-system/pools (secrets-store.csi.x-k8s.io), whose CustomResourceDefinition only flux-system/bp-secrets-store-csi (15b-driver.yaml, chart bp-secrets-store-csi) installs: on a cluster that does not serve the kind yet the kit's server-side dry-run fails")
}

func TestRawSecretProviderClassWithoutTheDriver(t *testing.T) {
	k := goodKit()
	k = append(k[:2], k[3:]...)
	oneRawFinding(t, k, rawOf(kindName, kindGroup, "ate-system/pools"),
		"whose CustomResourceDefinition only the chart bp-secrets-store-csi, of which the kit holds no release, installs")
}

func TestRawSecretProviderClassSuspendedDriver(t *testing.T) {
	k := goodKit()
	k[2].suspended = true
	oneRawFinding(t, k, rawOf(kindName, kindGroup, "ate-system/pools"),
		"only flux-system/bp-secrets-store-csi (15b-driver.yaml, chart bp-secrets-store-csi, suspended in this role) installs")
}

// The fault of 24 May 2026: a Certificate in the kit, whose definition a
// kit release renders.
func TestRawKindARelease(t *testing.T) {
	k := goodKit()
	k[0].crds = []string{"cert-manager.io/Certificate"}
	oneRawFinding(t, k, rawOf("Certificate", "cert-manager.io", "kube-system/tls"),
		"86-x.yaml holds the object Certificate kube-system/tls (cert-manager.io), whose CustomResourceDefinition only flux-system/bp-store (08-store.yaml, chart bp-store) installs")
}

func TestRawKindTwoReleases(t *testing.T) {
	k := goodKit()
	k[0].crds = []string{"cert-manager.io/Certificate"}
	k[4].crds = []string{"cert-manager.io/Certificate"}
	oneRawFinding(t, k, rawOf("Certificate", "cert-manager.io", "kube-system/tls"),
		"only flux-system/bp-store (08-store.yaml, chart bp-store) and flux-system/bp-quiet (30-quiet.yaml, chart bp-quiet) installs")
}

func TestRawKindTheKitDefines(t *testing.T) {
	k := goodKit()
	k[0].crds = []string{"cert-manager.io/Certificate"}
	crd := rawOf("CustomResourceDefinition", "apiextensions.k8s.io", "certificates.cert-manager.io")
	crd.defines = "cert-manager.io/Certificate"
	noRawFinding(t, k, crd, rawOf("Certificate", "cert-manager.io", "kube-system/tls"))
}

func TestRawKindBeforeTheKit(t *testing.T) {
	k := goodKit()
	k[0].crds = []string{"gateway.networking.k8s.io/Gateway", "source.toolkit.fluxcd.io/HelmRepository"}
	noRawFinding(t, k, rawOf("Gateway", "gateway.networking.k8s.io", "kube-system/cilium-gateway"),
		rawOf("HelmRepository", "source.toolkit.fluxcd.io", "flux-system/bp"))
}

func TestRawKindNoReleaseInstalls(t *testing.T) {
	noRawFinding(t, goodKit(), rawOf("Certificate", "cert-manager.io", "kube-system/tls"))
}

func write(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, text := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// A chart that vendors its upstream chart and takes a library by its path
// (bp-keycloak, SEC-221) lacks the library although charts/ is not empty; a
// library that charts/ holds, a dependency of a repository and a nested list of
// an entry name nothing.
func TestMissingLibraries(t *testing.T) {
	chartYAML := "apiVersion: v2\nname: bp-x\ndependencies:\n" +
		"  - name: upstream\n    version: \"1.0.0\"\n    repository: \"https://charts.example/repo\"\n" +
		"  # the library, by its path\n" +
		"  - name: some-lib\n    version: \"0.1.0\"\n    repository: \"file://../../some-lib/chart\"  # SEC-221\n" +
		"  - repository: 'file://../../other-lib/chart'\n    name: other-lib\n    import-values:\n      - child: a\n        parent: b\n" +
		"annotations:\n  name: not-a-dependency\n  repository: file://../../nowhere\n"
	root := write(t, map[string]string{"x/chart/Chart.yaml": chartYAML, "x/chart/charts/upstream-1.0.0.tgz": "-"})
	dir := filepath.Join(root, "x", "chart")
	want := filepath.Join(dir, "..", "..", "some-lib", "chart") + " " + filepath.Join(dir, "..", "..", "other-lib", "chart")
	if got := strings.Join(missingLibraries(dir, []byte(chartYAML)), " "); got != want {
		t.Fatalf("missing libraries %q, want %q", got, want)
	}
	if err := os.WriteFile(filepath.Join(dir, "charts", "some-lib-0.1.0.tgz"), []byte("-"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "charts", "other-lib"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "charts", "other-lib", "Chart.yaml"), []byte("name: other-lib\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := missingLibraries(dir, []byte(chartYAML)); len(got) != 0 {
		t.Fatalf("missing libraries %q although charts/ holds both", got)
	}
}

func TestPackSubstitutes(t *testing.T) {
	root := write(t, map[string]string{
		"p/provider-substitutes.yaml.tftpl": "# A: \"no\"\nA_ONE: \"1\"\nA_TWO: \"${region}\"\nA_THREE: \"x%{ if y }z%{ endif }\"\n  A_FOUR: \"indented is not an entry\"\n",
		"p/main.tf": `locals {
  B_OUTSIDE = "not in the block"
  pack_substitutes = { for r in var.regions : r.code => {
    B_ONE   = "1"
    B_TWO   = "${local.ip[r.code]}/32"
    B_THREE = tostring(var.port)
    B_FOUR  = var.storage_class
    A_ONE   = "2"
  } }
  B_AFTER = "after the block"
  pack_substitutes =
  {
    B_NEXT_LINE = "3"
  }
}
`,
	})
	got, err := kitunits.PackSubstitutes(filepath.Join(root, "p"))
	if err != nil {
		t.Fatal(err)
	}
	want := "A_ONE=1|B_ONE=1|A_ONE=2|B_NEXT_LINE=3"
	if strings.Join(got, "|") != want {
		t.Fatalf("got %q, want %q", strings.Join(got, "|"), want)
	}
	none, err := kitunits.PackSubstitutes(filepath.Join(root, "absent"))
	if err != nil || len(none) != 0 {
		t.Fatalf("a pack without either file: %q %v, want none and no error", none, err)
	}
}

func TestPlan(t *testing.T) {
	files := map[string]string{
		kitunits.BaseVars:      "K=1\n",
		kitunits.SecondaryVars: "K=2\n",
		kitunits.SharedKit:     "resources: []\n",
		"clusters/_template/providers/beta/kit/kustomization.yaml":             "resources: []\n",
		"clusters/_template/providers/gamma/kit/kustomization.yaml":            "resources: []\n",
		"infra/providers/alpha/pack.yaml":                                      "{}\n",
		"infra/providers/alpha/provider-substitutes.yaml.tftpl":                "K: \"3\"\n",
		"clusters/_template/providers/alpha/variables/provider-variables.yaml": "data:\n  # K: \"no\"\n  K: \"0\"\n  L: \"4\"\n",
		"clusters/_template/providers/alpha/kustomization.yaml":                "resources: []\n",
		"infra/providers/beta/pack.yaml":                                       "{}\n",
		"infra/providers/_shared/pack.yaml":                                    "{}\n",
	}
	root := write(t, files)
	work := t.TempDir()
	units, err := kitunits.Plan(root, work)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, u := range units {
		var vs []string
		for _, v := range u.Vars {
			vs = append(vs, filepath.Base(v))
		}
		got = append(got, u.String()+" "+strings.Join(vs, "+"))
	}
	want := []string{
		"clusters/_template/bootstrap-kit/kustomization.yaml (pack alpha, primary) today.env+pack-alpha.env",
		"clusters/_template/bootstrap-kit/kustomization.yaml (pack alpha, secondary) today.env+two-region-secondary.env+pack-alpha.env",
		"clusters/_template/providers/beta/kit/kustomization.yaml (pack beta, primary) today.env",
		"clusters/_template/providers/beta/kit/kustomization.yaml (pack beta, secondary) today.env+two-region-secondary.env",
		"clusters/_template/providers/gamma/kit/kustomization.yaml (no pack, the base values, primary) today.env",
		"clusters/_template/providers/gamma/kit/kustomization.yaml (no pack, the base values, secondary) today.env+two-region-secondary.env",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("units:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	b, err := os.ReadFile(filepath.Join(work, "pack-alpha.env")) // #nosec G304 -- a file the test wrote
	if err != nil || string(b) != "K=0\nL=4\nK=3\n" {
		t.Fatalf("pack-alpha.env: %q %v, want the pack's constants K=0 and L=4, then the substitute K=3", b, err)
	}
	if o := units[0].Overlay; o != "clusters/_template/providers/alpha/kustomization.yaml" || units[2].Overlay != "" {
		t.Fatalf("the overlays are %q and %q, want alpha's own and none", o, units[2].Overlay)
	}
	delete(files, kitunits.SecondaryVars)
	if _, err := kitunits.Plan(write(t, files), work); err == nil || !strings.Contains(err.Error(), kitunits.SecondaryVars) {
		t.Fatalf("a missing value set: %v, want an error that names it", err)
	}
}

// ---------------------------------------------------------------- the render and the run, with tools

// The cases that render need helm, yq, bash and Go on PATH. Without them they
// skip, unless KIT_SPC_DEPENDS_TOOLS=required (the tree-guards step sets it):
// then a missing tool fails them.
func needTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"helm", "yq", "bash", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("KIT_SPC_DEPENDS_TOOLS") == "required" {
				t.Fatalf("%s is not on PATH, and KIT_SPC_DEPENDS_TOOLS=required", tool)
			}
			t.Skipf("%s is not on PATH", tool)
		}
	}
}

func chart(name, templates string) map[string]string {
	dir := "platform/" + strings.TrimPrefix(name, "bp-") + "/chart/"
	return map[string]string{
		dir + "Chart.yaml":          "apiVersion: v2\nname: " + name + "\nversion: 0.1.0\n",
		dir + "values.yaml":         "sso:\n  enabled: false\n",
		dir + "templates/main.yaml": templates,
	}
}

const spc = `apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: {{ .Release.Name }}-sso
spec:
  provider: openbao
`

func hr(slot, name, chartName, extra string) string {
	return `# slot ` + slot + `
apiVersion: v1
kind: Namespace
metadata:
  name: not-a-release
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: ` + name + `
  namespace: flux-system
spec:
  releaseName: ` + strings.TrimPrefix(name, "bp-") + `
  targetNamespace: ` + strings.TrimPrefix(name, "bp-") + `
  chart:
    spec:
      chart: ` + chartName + `
      sourceRef: {kind: HelmRepository, name: bp, namespace: flux-system}
` + extra
}

const toDriver = "  dependsOn:\n    - name: bp-secrets-store-csi\n      namespace: flux-system\n"

// fixture is a tree that holds: the shared kit, applied by pack alpha, whose
// literal substitute turns on the SecretProviderClass of bp-app (the base
// values leave it off), and the own kit of pack beta. bp-console renders the
// kind only when the cluster serves it and is suspended in the secondary role;
// bp-store renders it only as a test hook, which its release does not enable.
func fixture() map[string]string {
	t := map[string]string{
		kubeversion.Manifest:                                       "k3sVersion: v1.35.10+k3s1\n",
		kitunits.BaseVars:                                          "APP_SSO=false\nSECONDARY_HR_SUSPEND=false\n",
		kitunits.SecondaryVars:                                     "SECONDARY_HR_SUSPEND=true\n",
		"infra/providers/alpha/pack.yaml":                          "{}\n",
		"infra/providers/alpha/provider-substitutes.yaml.tftpl":    "APP_SSO: \"true\"\nOTHER: \"${computed}\"\n",
		"infra/providers/beta/pack.yaml":                           "{}\n",
		kitunits.SharedKit:                                         "resources:\n  - 08-store.yaml\n  - 15b-driver.yaml\n  - 13-console.yaml\n  - 25-app.yaml\n",
		"clusters/_template/bootstrap-kit/08-store.yaml":           hr("08", "bp-store", "bp-store", ""),
		"clusters/_template/bootstrap-kit/15b-driver.yaml":         hr("15b", "bp-secrets-store-csi", "bp-secrets-store-csi", "  dependsOn:\n    - name: bp-store\n"),
		"clusters/_template/bootstrap-kit/13-console.yaml":         hr("13", "bp-console", "bp-console", "  suspend: ${SECONDARY_HR_SUSPEND:=false}\n"+toDriver),
		"clusters/_template/bootstrap-kit/25-app.yaml":             hr("25", "bp-app", "bp-app", toDriver+"  values:\n    sso:\n      enabled: ${APP_SSO:=false}\n"),
		"clusters/_template/providers/beta/kit/kustomization.yaml": "resources:\n  - ../../../bootstrap-kit/08-store.yaml\n  - ../../../bootstrap-kit/15b-driver.yaml\n  - ../../../bootstrap-kit/13-console.yaml\n  - local-path.yaml\n",
		"clusters/_template/providers/beta/kit/local-path.yaml": `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: local-path
  namespace: flux-system
spec:
  chart:
    spec:
      chart: ./deploy/chart/local-path-provisioner
      sourceRef: {kind: GitRepository, name: local-path-provisioner}
`,
	}
	for k, v := range chart("bp-store", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: store\n---\n"+strings.Replace(spc, "metadata:\n", "metadata:\n  annotations:\n    helm.sh/hook: test\n", 1)) {
		t[k] = v
	}
	for k, v := range chart("bp-secrets-store-csi", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: driver\n") {
		t[k] = v
	}
	for k, v := range chart("bp-console", "{{- if .Capabilities.APIVersions.Has \"secrets-store.csi.x-k8s.io/v1\" }}\n"+spc+"{{- end }}\n") {
		t[k] = v
	}
	for k, v := range chart("bp-app", "{{- if .Values.sso.enabled }}\n"+spc+"{{- end }}\n") {
		t[k] = v
	}
	return t
}

func runOn(t *testing.T, files map[string]string) (int, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run([]string{"-root", write(t, files)}, &out, &errb)
	return code, out.String() + errb.String()
}

func expect(t *testing.T, files map[string]string, code int, lines ...string) {
	t.Helper()
	got, text := runOn(t, files)
	if got != code {
		t.Fatalf("exit %d, want %d:\n%s", got, code, text)
	}
	for _, l := range lines {
		if !strings.Contains(text, l) {
			t.Fatalf("the output has no line holding %q:\n%s", l, text)
		}
	}
}

const (
	shared = "clusters/_template/bootstrap-kit/kustomization.yaml"
	beta   = "clusters/_template/providers/beta/kit/kustomization.yaml"
)

func TestRunHolds(t *testing.T) {
	needTools(t)
	// shared kit, primary: bp-console and bp-app; secondary: bp-app (bp-console
	// is suspended); beta kit, primary: bp-console; secondary: none. bp-store's
	// object is a test hook its release does not enable.
	expect(t, fixture(), 0,
		"kit-spc-depends: 4 unit(s) (kit, pack, role); 4 release(s) render SecretProviderClass across them; 0 finding(s).",
		"kit-spc-depends: ok "+shared+" (pack alpha, primary): flux-system/bp-app (clusters/_template/bootstrap-kit/25-app.yaml, chart bp-app) renders SecretProviderClass app/app-sso, and waits for flux-system/bp-secrets-store-csi",
		"kit-spc-depends: ok "+shared+" (pack alpha, secondary): flux-system/bp-app",
		"kit-spc-depends: ok "+beta+" (pack beta, primary): flux-system/bp-console (clusters/_template/bootstrap-kit/13-console.yaml, chart bp-console) renders SecretProviderClass console/console-sso, and waits for flux-system/bp-secrets-store-csi")
}

func TestRunEdgeMissing(t *testing.T) {
	needTools(t)
	f := fixture()
	f["clusters/_template/bootstrap-kit/25-app.yaml"] = hr("25", "bp-app", "bp-app", "  values:\n    sso:\n      enabled: ${APP_SSO:=false}\n")
	expect(t, f, 1,
		"kit-spc-depends: FINDING "+shared+" (pack alpha, primary): flux-system/bp-app (clusters/_template/bootstrap-kit/25-app.yaml, chart bp-app) renders SecretProviderClass app/app-sso, and its spec.dependsOn does not name flux-system/bp-secrets-store-csi",
		"kit-spc-depends: FINDING "+shared+" (pack alpha, secondary): flux-system/bp-app",
		"2 finding(s).")
}

// The switch stands only in a values document of the kit, which the release
// reads through valuesFrom: the render must see it, as the cluster does.
func TestRunSwitchInAValuesDocument(t *testing.T) {
	needTools(t)
	f := fixture()
	f["clusters/_template/bootstrap-kit/25-app.yaml"] = `apiVersion: v1
kind: ConfigMap
metadata:
  name: app-defaults
  namespace: flux-system
data:
  values.yaml: |
    sso:
      enabled: ${APP_SSO:=false}
---
` + hr("25", "bp-app", "bp-app", "  valuesFrom:\n    - kind: ConfigMap\n      name: app-defaults\n")
	expect(t, f, 1,
		"kit-spc-depends: FINDING "+shared+" (pack alpha, primary): flux-system/bp-app (clusters/_template/bootstrap-kit/25-app.yaml, chart bp-app) renders SecretProviderClass app/app-sso, and its spec.dependsOn does not name flux-system/bp-secrets-store-csi",
		"2 finding(s).")
}

func TestRunPackKitWithoutTheDriver(t *testing.T) {
	needTools(t)
	f := fixture()
	f[beta] = "resources:\n  - ../../../bootstrap-kit/13-console.yaml\n  - local-path.yaml\n"
	expect(t, f, 1,
		"kit-spc-depends: FINDING "+beta+" (pack beta, primary): flux-system/bp-console (clusters/_template/bootstrap-kit/13-console.yaml, chart bp-console) renders SecretProviderClass console/console-sso, and the kit holds no release of chart bp-secrets-store-csi that is not suspended: the kind never arrives",
		"1 finding(s).")
}

func TestRunPackKitWithoutWhatTheDriverNeeds(t *testing.T) {
	needTools(t)
	f := fixture()
	f[beta] = "resources:\n  - ../../../bootstrap-kit/15b-driver.yaml\n  - ../../../bootstrap-kit/13-console.yaml\n  - local-path.yaml\n"
	expect(t, f, 1,
		"kit-spc-depends: FINDING "+beta+" (pack beta, primary): the driver's release flux-system/bp-secrets-store-csi (clusters/_template/bootstrap-kit/15b-driver.yaml) depends on flux-system/bp-store (through flux-system/bp-secrets-store-csi), which neither the kit nor the pack's overlay holds",
		"kit-spc-depends: FINDING "+beta+" (pack beta, secondary): the driver's release")
}

// The driver waits for a release that the pack names and that stands in the
// pack's overlay, not in the kit: slot 15b's STORAGE_DRIVER_RELEASE (SOV-642).
func TestRunTheDriverNeedsAReleaseOfThePack(t *testing.T) {
	needTools(t)
	const driver, variables = "clusters/_template/bootstrap-kit/15b-driver.yaml", "clusters/_template/providers/alpha/variables/provider-variables.yaml"
	with := func(name, disk string) map[string]string {
		f := fixture()
		f[driver] = hr("15b", "bp-secrets-store-csi", "bp-secrets-store-csi", "  dependsOn:\n    - name: bp-store\n    - name: ${DISK_RELEASE:=DISK_RELEASE-is-empty}\n")
		f["clusters/_template/providers/beta/variables/provider-variables.yaml"] = "data:\n  DISK_RELEASE: \"local-path\"\n"
		f[variables] = "data:\n  DISK_RELEASE: \"" + name + "\"\n"
		f["clusters/_template/providers/alpha/kustomization.yaml"] = "resources:\n  - sources\n  - ../../bootstrap-kit/55-disk.yaml\n"
		f["clusters/_template/providers/alpha/sources/kustomization.yaml"] = "resources: []\n"
		f["clusters/_template/bootstrap-kit/55-disk.yaml"] = hr("55", "bp-disk", "bp-disk", disk)
		return f
	}
	expect(t, with("bp-disk", "  dependsOn:\n    - name: bp-store\n"), 0, "0 finding(s).")
	where := "kit-spc-depends: FINDING " + shared + " (pack alpha, primary): the driver's release flux-system/bp-secrets-store-csi (" + driver + ") depends on flux-system/"
	expect(t, with("bp-other", ""), 1, where+"bp-other (through flux-system/bp-secrets-store-csi), which neither")
	expect(t, with("bp-disk", "  suspend: true\n"), 1, where+"bp-disk (clusters/_template/bootstrap-kit/55-disk.yaml, through flux-system/bp-secrets-store-csi), which is suspended here")
	expect(t, with("bp-disk", "  dependsOn:\n    - name: bp-app\n"), 1, "and the driver's release flux-system/bp-secrets-store-csi depends on it: an edge to the driver would be a cycle")
}

func TestRunTheBaseValuesAlone(t *testing.T) {
	needTools(t)
	// Without the pack's literal substitute bp-app renders no SecretProviderClass,
	// so the missing edge of TestRunEdgeMissing is not a finding: the guard reads
	// the pack's values, not only the base set.
	f := fixture()
	f["infra/providers/alpha/provider-substitutes.yaml.tftpl"] = "APP_SSO: \"${computed}\"\n"
	f["clusters/_template/bootstrap-kit/25-app.yaml"] = hr("25", "bp-app", "bp-app", "  values:\n    sso:\n      enabled: ${APP_SSO:=false}\n")
	expect(t, f, 0, "2 release(s) render SecretProviderClass across them; 0 finding(s).")
}

func TestRunNothingRendersTheKind(t *testing.T) {
	needTools(t)
	f := fixture()
	f["infra/providers/alpha/provider-substitutes.yaml.tftpl"] = ""
	for k, v := range chart("bp-console", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: console\n") {
		f[k] = v
	}
	expect(t, f, 2, "no release of any kit renders a SecretProviderClass")
}

func TestRunChartOutsideTheTree(t *testing.T) {
	needTools(t)
	f := fixture()
	f["clusters/_template/providers/beta/kit/local-path.yaml"] = strings.Replace(f["clusters/_template/providers/beta/kit/local-path.yaml"], "name: local-path\n", "name: other-path\n", 1)
	expect(t, f, 2, `the chart "./deploy/chart/local-path-provisioner" of flux-system/other-path is not a chart of this tree`)
}

func TestRunStaleOutsideEntry(t *testing.T) {
	needTools(t)
	f := fixture()
	f[beta] = "resources:\n  - ../../../bootstrap-kit/08-store.yaml\n  - ../../../bootstrap-kit/15b-driver.yaml\n  - ../../../bootstrap-kit/13-console.yaml\n"
	expect(t, f, 1, "kit-spc-depends: STALE outsideTree names flux-system/local-path, which no kit holds")
}

// A raw SecretProviderClass in a kit file beside the driver's release fails
// the shared kit in both roles; the pack's own kit does not hold the file.
func TestRunRawSecretProviderClass(t *testing.T) {
	needTools(t)
	f := fixture()
	f["clusters/_template/bootstrap-kit/25-app.yaml"] += "---\n" + strings.Replace(spc, "{{ .Release.Name }}-sso\n", "pools\n  namespace: app\n", 1)
	expect(t, f, 1,
		"kit-spc-depends: FINDING "+shared+" (pack alpha, primary): clusters/_template/bootstrap-kit/25-app.yaml holds the object SecretProviderClass app/pools (secrets-store.csi.x-k8s.io), whose CustomResourceDefinition only flux-system/bp-secrets-store-csi (clusters/_template/bootstrap-kit/15b-driver.yaml, chart bp-secrets-store-csi) installs",
		"kit-spc-depends: FINDING "+shared+" (pack alpha, secondary): clusters/_template/bootstrap-kit/25-app.yaml holds the object SecretProviderClass app/pools",
		"2 finding(s).")
}

// A definition in a chart's crds/ folder is read (helm template
// --include-crds), and a raw object of its kind in the kit is a finding.
func TestRunRawKindOfAChartsCRDsFolder(t *testing.T) {
	needTools(t)
	f := fixture()
	f["platform/store/chart/crds/stores.yaml"] = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: stores.store.example.org
spec:
  group: store.example.org
  names: {kind: Store, plural: stores}
  scope: Namespaced
  versions: [{name: v1, served: true, storage: true, schema: {openAPIV3Schema: {type: object}}}]
`
	f["clusters/_template/bootstrap-kit/13-console.yaml"] += "---\napiVersion: store.example.org/v1\nkind: Store\nmetadata:\n  name: main\n  namespace: console\n"
	expect(t, f, 1,
		"kit-spc-depends: FINDING "+shared+" (pack alpha, primary): clusters/_template/bootstrap-kit/13-console.yaml holds the object Store console/main (store.example.org), whose CustomResourceDefinition only flux-system/bp-store (clusters/_template/bootstrap-kit/08-store.yaml, chart bp-store) installs",
		"kit-spc-depends: FINDING "+beta+" (pack beta, primary): clusters/_template/bootstrap-kit/13-console.yaml holds the object Store console/main",
		"4 finding(s).")
}

// install.crds Skip keeps a chart's crds/ folder off the cluster, so the
// release does not install the kind.
func TestRunRawKindCRDsSkipped(t *testing.T) {
	needTools(t)
	f := fixture()
	f["platform/store/chart/crds/stores.yaml"] = "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: stores.store.example.org\nspec:\n  group: store.example.org\n  names: {kind: Store, plural: stores}\n  scope: Namespaced\n  versions: [{name: v1, served: true, storage: true}]\n"
	f["clusters/_template/bootstrap-kit/08-store.yaml"] = hr("08", "bp-store", "bp-store", "  install:\n    crds: Skip\n")
	f["clusters/_template/bootstrap-kit/13-console.yaml"] += "---\napiVersion: store.example.org/v1\nkind: Store\nmetadata:\n  name: main\n  namespace: console\n"
	expect(t, f, 0, "0 finding(s).")
}

func TestRunKitEntryNotAFile(t *testing.T) {
	needTools(t)
	f := fixture()
	f[beta] = "resources:\n  - ../../../bootstrap-kit\n"
	expect(t, f, 2, "the entry ../../../bootstrap-kit is not a file")
}
