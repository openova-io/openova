// cloudinit_path_test.go — locks the bootstrap-kit Flux Kustomization
// path against per-FQDN-directory regression (issue #218).
//
// Issue #218 (P0): every fresh Sovereign provision failed Phase-1
// because the cloud-init template selected a per-FQDN tree
// (`!/clusters/${sovereign_fqdn}`) and pointed the bootstrap-kit
// Kustomization at `./clusters/${sovereign_fqdn}/bootstrap-kit` — a
// directory that was NEVER committed before provisioning. Flux on
// the new cluster reconciled with:
//
//	stat /tmp/kustomization-…/clusters/<fqdn>/bootstrap-kit:
//	  no such file or directory
//
// Canonical fix: the catalogue holds `clusters/_template` (since SOV-510
// the kit artifact, the OCIRepository catalog), Kustomization paths point at `clusters/_template/{bootstrap-kit,
// infrastructure}`, and Flux's `postBuild.substitute.SOVEREIGN_FQDN`
// interpolates the Sovereign's FQDN into the template manifests at
// apply time.
//
// These tests pin every part of that fix. A regression that re-
// introduces per-FQDN paths into the cloud-init template lands here
// as a test failure, NOT as a stalled Phase-1 on a customer's first
// Sovereign.
package provisioner

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// modulePath resolves the canonical OpenTofu module directory from the
// test binary's CWD. The provisioner package lives at
// products/catalyst/bootstrap/api/internal/provisioner, so the module
// is six directories up. We resolve via filepath.Abs to keep the test
// stable when `go test` runs in different working directories
// (toolchain default is the package dir).
func modulePath(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	// products/catalyst/bootstrap/api/internal/provisioner → repo root
	repoRoot := filepath.Clean(filepath.Join(cwd, "..", "..", "..", "..", "..", ".."))
	// #3145 — the cloud-init control-plane template is now ONE cloud-agnostic
	// template at infra/providers/_shared/ (collapsed from the per-provider
	// hetzner/ + huawei/ copies). Every provider's main.tf renders it.
	return filepath.Join(repoRoot, "infra", "providers", "_shared")
}

// readCloudInit reads the canonical cloud-agnostic cloud-init control-plane
// template from infra/providers/_shared/cloudinit-control-plane.tftpl (#3145),
// followed by the six child Kustomizations of its root Kustomization, the
// files of clusters/_template/root/base-primary (SOV-154): together they are
// the Flux documents of first boot that the guards of this package read.
func readCloudInit(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(modulePath(t), "..", "..", "..", "clusters", "_template", "root", "base-primary")
	out := ""
	for _, p := range []string{filepath.Join(modulePath(t), "cloudinit-control-plane.tftpl"), filepath.Join(dir, "bootstrap-kit.yaml"),
		filepath.Join(dir, "sovereign-tls.yaml"), filepath.Join(dir, "bootstrap-kit-crs.yaml"),
		filepath.Join(dir, "sovereign-region-bootstrap.yaml"), filepath.Join(dir, "infrastructure-providers.yaml"),
		filepath.Join(dir, "provider-pack.yaml")} {
		raw, err := os.ReadFile(filepath.Clean(p))
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		out += string(raw) + "\n---\n"
	}
	return out
}

// TestRootKustomization_OneRootChildrenFromFolder (SOV-154): the template
// applies one Flux Kustomization, sovereign-root, with no wait and no timeout,
// so it never holds its children behind their health; the six children are
// the files that readCloudInit appends.
func TestRootKustomization_OneRootChildrenFromFolder(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(modulePath(t), "cloudinit-control-plane.tftpl"))
	if err != nil {
		t.Fatalf("read the template: %v", err)
	}
	tpl := string(raw)
	if strings.Count(tpl, "\n      kind: Kustomization\n      metadata:\n        name: sovereign-root\n") != 1 || strings.Count(tpl, "kind: Kustomization\n") != 1 {
		t.Errorf("SOV-154: the cloud-init template must define exactly one Flux Kustomization, sovereign-root")
	}
	root, _, _ := strings.Cut(tpl[strings.Index(tpl+"name: sovereign-root", "name: sovereign-root"):], "\n      ---\n")
	if regexp.MustCompile(`(?m)^ +(wait|timeout|dependsOn):`).MatchString(root) {
		t.Errorf("SOV-154: the root Kustomization carries no wait, timeout or dependsOn")
	}
	if n := strings.Count(readCloudInit(t), "kind: Kustomization\n"); n != 7 {
		t.Errorf("SOV-154: the template and the files of its root must define 7 Flux Kustomizations, not %d", n)
	}
}

// TestStageModule_StagesSharedSibling is the structural guard for #3145/#3146.
// The cloud-init template references ${path.module}/../_shared/..., so the
// provisioner MUST stage infra/providers/_shared/ as a sibling of the
// per-deployment workdir — otherwise `tofu plan` fails with
// "no file exists at ./../_shared/cloudinit-control-plane.tftpl" (caught LIVE
// on hw119 2026-06-09, AFTER tofu test + the render harness passed, because
// both run in-repo where _shared is already a sibling). Only staging like the
// provisioner does catches this gap — hence this test.
func TestStageModule_StagesSharedSibling(t *testing.T) {
	providersDir := filepath.Dir(modulePath(t)) // <repo>/infra/providers
	huaweiSrc := filepath.Join(providersDir, "huawei")
	if _, err := os.Stat(huaweiSrc); err != nil {
		t.Skipf("huawei module not found: %v", err)
	}
	work := t.TempDir()
	deployDir := filepath.Join(work, "dep-test")
	if err := os.MkdirAll(deployDir, 0o700); err != nil {
		t.Fatalf("mkdir deployDir: %v", err)
	}
	if err := stageModule(huaweiSrc, deployDir); err != nil {
		t.Fatalf("stageModule: %v", err)
	}
	if _, err := os.Stat(filepath.Join(deployDir, "main.tf")); err != nil {
		t.Errorf("provider main.tf not staged into workdir: %v", err)
	}
	// _shared must land as a sibling of deployDir so ${path.module}/../_shared/ resolves.
	shared := filepath.Join(work, "_shared", "cloudinit-control-plane.tftpl")
	if _, err := os.Stat(shared); err != nil {
		t.Errorf("#3145 regression: _shared not staged as workdir sibling (%s): %v — tofu plan would fail 'no file exists at ./../_shared/...'", shared, err)
	}
}

// TestCloudInit_CatalogIsTheVerifiedKitArtifact proves the catalogue the
// root Kustomization reads is the kit artifact (SOV-510): the OCIRepository
// catalog, verified with cosign and the Secret release-signing-key, and no
// Git source of the catalogue in the template or a root child; and that no
// per-FQDN selector (issue #218's `!/clusters/${sovereign_fqdn}`, a
// directory no provisioning step creates) comes back.
func TestCloudInit_CatalogIsTheVerifiedKitArtifact(t *testing.T) {
	tpl := readCloudInit(t)

	for _, want := range []string{"kind: OCIRepository\n      metadata:\n        name: catalog\n", "verify:\n          provider: cosign\n          secretRef:\n            name: release-signing-key\n",
		"sourceRef:\n          kind: OCIRepository\n          name: catalog\n", "create secret generic release-signing-key --from-literal=cosign.pub="} {
		if !strings.Contains(tpl, want) {
			t.Errorf("the template must hold %q: the catalogue is the verified kit artifact", want)
		}
	}
	for _, gone := range []string{"kind: GitRepository\n      metadata:\n        name: openova", "kind: GitRepository\n    name: openova", "kind: GitRepository\n          name: openova"} {
		if strings.Contains(tpl, gone) {
			t.Errorf("the template or a root child still reads the Git source of the catalogue: %q", gone)
		}
	}
	// The per-FQDN selector that issue #218 identified as the root
	// cause must NOT reappear in operative YAML. A regression here
	// would silently send every fresh Sovereign back to the original
	// failure mode. The pre-fix line was bare in the YAML
	// `ignore:` block (no leading `#`); the per-issue-218 commit
	// retains a comment that quotes the old form for context. Scope
	// the check to non-comment lines so the explanatory text is
	// allowed.
	for i, line := range strings.Split(tpl, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(line, "!/clusters/${sovereign_fqdn}") {
			t.Errorf("line %d carries per-FQDN selector `!/clusters/${sovereign_fqdn}` outside a comment — issue #218 regression:\n  %s", i+1, line)
		}
	}
}

// TestCloudInit_BootstrapKitPathPointsAtTemplate proves the
// bootstrap-kit Kustomization's `spec.path` is the shared
// `./clusters/_template/bootstrap-kit` directory, not a per-FQDN
// path that doesn't exist before provisioning runs.
func TestCloudInit_BootstrapKitPathPointsAtTemplate(t *testing.T) {
	tpl := readCloudInit(t)

	const want = "path: ./clusters/_template/bootstrap-kit"
	if !strings.Contains(tpl, want) {
		t.Errorf("bootstrap-kit Kustomization.spec.path must be %q (was missing — issue #218 fix not in place)", want)
	}
	// Per-FQDN regression guard: the pre-fix path string was
	// `./clusters/${sovereign_fqdn}/bootstrap-kit` and produced
	//   stat /tmp/kustomization-…/clusters/<fqdn>/bootstrap-kit:
	//     no such file or directory
	// on every provision. Lock it out.
	const banned = "path: ./clusters/${sovereign_fqdn}/bootstrap-kit"
	if strings.Contains(tpl, banned) {
		t.Errorf("bootstrap-kit Kustomization.spec.path must NOT be per-FQDN %q (issue #218 regression)", banned)
	}
}

// TestCloudInit_InfrastructurePathPointsAtTemplate is the sibling
// guard for the second Kustomization (infrastructure-config) which
// installs Provider + ProviderConfig + Compositions and depends on
// bootstrap-kit. Same shape, same regression class.
func TestCloudInit_InfrastructurePathPointsAtTemplate(t *testing.T) {
	tpl := readCloudInit(t)

	const want = "path: ./clusters/_template/infrastructure"
	if !strings.Contains(tpl, want) {
		t.Errorf("infrastructure-config Kustomization.spec.path must be %q (was missing — issue #218 fix not in place)", want)
	}
	const banned = "path: ./clusters/${sovereign_fqdn}/infrastructure"
	if strings.Contains(tpl, banned) {
		t.Errorf("infrastructure-config Kustomization.spec.path must NOT be per-FQDN %q (issue #218 regression)", banned)
	}
}

// TestCloudInit_PostBuildSubstituteFQDN proves every inline Flux
// Kustomization of the template substitutes SOVEREIGN_FQDN, which is
// what makes the shared template tree usable per Sovereign. Without it
// the manifests would render with the literal `${SOVEREIGN_FQDN}`
// placeholder in label values, ingress hostnames and HelmRelease values
// (issue #218).
//
// Since SOV-130 the value is no longer written inline on each
// Kustomization. It lives once in the ConfigMap
// flux-system/sovereign-variables, and every inline Kustomization reads
// that ConfigMap through postBuild.substituteFrom. The test asserts
// both halves: the ConfigMap carries the key with the OpenTofu variable
// on its right-hand side, and no inline Kustomization is left without
// the reference (the partial-fix regression of issue #218, in its new
// shape).
func TestCloudInit_PostBuildSubstituteFQDN(t *testing.T) {
	tpl := readCloudInit(t)

	// The ConfigMap holds the key. `${sovereign_fqdn}` is the OpenTofu
	// template variable; OpenTofu interpolates it before the cloud-init
	// userdata leaves the catalyst-api Pod.
	const want = "SOVEREIGN_FQDN: ${sovereign_fqdn}"
	if !strings.Contains(tpl, want) {
		t.Errorf("the variables ConfigMap must include %q so ${SOVEREIGN_FQDN} placeholders in clusters/_template render correctly (issue #218)", want)
	}
	const cm = "name: sovereign-variables"
	if !strings.Contains(tpl, "kind: ConfigMap") || !strings.Contains(tpl, cm) {
		t.Fatalf("the template must write the ConfigMap flux-system/sovereign-variables (SOV-130)")
	}

	// Every inline Flux Kustomization reads the ConfigMap. A segment is
	// the text from one `kind: Kustomization` line to the next.
	segs := strings.Split(tpl, "kind: Kustomization")
	if len(segs) < 3 {
		t.Fatalf("expected at least two inline Flux Kustomizations in the template, found %d", len(segs)-1)
	}
	for i, seg := range segs[1:] {
		if !strings.Contains(seg, "substituteFrom:") || !strings.Contains(seg, cm) {
			t.Errorf("inline Kustomization %d of %d does not read the ConfigMap sovereign-variables through postBuild.substituteFrom, so it would render ${SOVEREIGN_FQDN} unsubstituted (issue #218 partial-fix regression)", i+1, len(segs)-1)
		}
	}
}

// TestCloudInit_NoPerFQDNPathReferences is the catch-all regression
// guard: NO substring of the form `clusters/${sovereign_fqdn}`
// appears as an actual Flux resource path/ignore selector anywhere
// in the rendered cloud-init template. Comments are out-of-scope
// (we may legitimately reference the prior shape in the
// "issue #218" explanatory comment), but operative YAML keys
// (`path:`, `ignore:`) MUST NOT carry that string.
func TestCloudInit_NoPerFQDNPathReferences(t *testing.T) {
	tpl := readCloudInit(t)

	// Walk lines; flag any line that is operative YAML (not a
	// pure-comment line whose first non-whitespace char is `#`)
	// and contains `clusters/${sovereign_fqdn}`.
	for i, line := range strings.Split(tpl, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue // comment — explanatory references are fine
		}
		if !strings.Contains(line, "clusters/${sovereign_fqdn}") {
			continue
		}
		t.Errorf("line %d carries per-FQDN path `clusters/${sovereign_fqdn}` outside a comment — issue #218 regression:\n  %s", i+1, line)
	}
}

// reflectorNamespacesRE matches an operative reflector reflection-{allowed,auto}-namespaces
// annotation line and captures the quoted CSV value.
var reflectorNamespacesRE = regexp.MustCompile(
	`reflector\.v1\.k8s\.emberstack\.com/reflection-(?:allowed|auto)-namespaces:\s*"([^"]*)"`,
)

// commaQuantifierRE matches a regex bounded-repetition quantifier that contains a
// literal comma, e.g. `{2,30}` or `{1,}`. The emberstack reflector parses a
// reflection-*-namespaces annotation as a COMMA-SEPARATED list of regex entries,
// so any `{m,n}` quantifier is split mid-pattern into two broken fragments.
var commaQuantifierRE = regexp.MustCompile(`\{\d+,\d*\}`)

// TestCloudInit_ReflectorNamespacesNoCommaQuantifier is the #4423 regression guard.
//
// #4332 added the signup slug validator `[a-z][a-z0-9-]{2,30}` verbatim to the
// `ghcr-pull` reflector reflection-{allowed,auto}-namespaces annotations so the
// pull secret would reflect into bare-slug per-Org namespaces (`oc272x9q` etc.,
// renamed from `org-<uuid>` in #4293). But the reflector splits each annotation
// value on commas BEFORE compiling each entry as a regex — so `{2,30}`'s comma
// split the pattern into `[a-z][a-z0-9-]{2` + `30}`, neither of which matches any
// slug. `ghcr-pull` therefore STILL never reflected → openclaw-controller (a
// private ghcr image) stayed ImagePullBackOff on every fresh funnel Org, the last
// blocker on #4272. The comma-FREE equivalent `[a-z][a-z0-9-]*` survives the
// split and covers every slug `{2,30}` accepted.
//
// This guard fails if ANY reflector reflection-*-namespaces annotation re-
// introduces a `{m,n}` comma quantifier, and asserts the comma-free slug pattern
// stays present so the fix can't silently regress back to the broken form.
//
// SEC-154: the manifest of ghcr-pull, and with it these lists, moved from the
// first-boot template to clusters/_template/bootstrap-secrets/ghcr-pull.yaml,
// which Flux renders from the seed Secret; the guard reads it besides the
// first-boot documents.
func TestCloudInit_ReflectorNamespacesNoCommaQuantifier(t *testing.T) {
	p := filepath.Join(modulePath(t), "..", "..", "..", "clusters", "_template", "bootstrap-secrets", "ghcr-pull.yaml")
	raw, err := os.ReadFile(filepath.Clean(p))
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	for _, f := range reflectorNamespacesFindings(readCloudInit(t) + string(raw)) {
		t.Error(f)
	}
}

// reflectorNamespacesFindings judges a text: one finding per operative reflector
// reflection-*-namespaces annotation whose list carries a `{m,n}` quantifier,
// and one when no such annotation holds the comma-free slug pattern.
func reflectorNamespacesFindings(text string) []string {
	var findings []string
	sawSlugPattern := false
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue // comment — explanatory references to the old broken form are fine
		}
		m := reflectorNamespacesRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		value := m[1]
		if loc := commaQuantifierRE.FindString(value); loc != "" {
			findings = append(findings, "reflector reflection-*-namespaces carries a comma-bearing quantifier "+loc+" — #4423 regression. The reflector comma-splits this annotation, breaking the regex mid-pattern. Use a comma-free form (e.g. `[a-z][a-z0-9-]*`):\n  "+trimmed)
		}
		if strings.Contains(value, "[a-z][a-z0-9-]*") {
			sawSlugPattern = true
		}
	}
	if !sawSlugPattern {
		findings = append(findings, "expected the comma-free slug pattern `[a-z][a-z0-9-]*` in at least one reflector reflection-*-namespaces annotation so bare-slug per-Org namespaces (oc272x9q etc.) receive ghcr-pull — #4423 fix not in place")
	}
	return findings
}

// TestCloudInit_ReflectorNamespacesCommaQuantifierIsAFinding (SEC-154): the
// check of the guard above can fail. A list with a `{m,n}` quantifier is a
// finding; the same list without it is none.
func TestCloudInit_ReflectorNamespacesCommaQuantifierIsAFinding(t *testing.T) {
	list := "    reflector.v1.k8s.emberstack.com/reflection-auto-namespaces: \"org-services,org-[a-z0-9]{2,30},[a-z][a-z0-9-]*\"\n"
	if got := reflectorNamespacesFindings(list); len(got) != 1 || !strings.Contains(got[0], "{2,30}") {
		t.Errorf("a list with {2,30}: findings %q, want one that names {2,30}", got)
	}
	if got := reflectorNamespacesFindings(strings.Replace(list, "org-[a-z0-9]{2,30}", "org-[a-z0-9]*", 1)); len(got) != 0 {
		t.Errorf("the same list without the quantifier: findings %q, want none", got)
	}
}

// TestProviderPack_PinnedByValue (CLD-144): the child Kustomization that
// applies the overlay of the provider pack, read as YAML and compared field by
// field. No wait (a waiting Kustomization on either side of the kit would
// deadlock), prune, the source and the substitutes of every child, the one
// dependency of the kit, the component that marks an overlay, and the path
// that fails closed when the kit key is empty. A field added or changed fails.
func TestProviderPack_PinnedByValue(t *testing.T) {
	file := filepath.Join(modulePath(t), "..", "..", "..", "clusters", "_template", "root", "base-primary", "provider-pack.yaml")
	raw, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	want := map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
		"kind":       "Kustomization",
		"metadata":   map[string]any{"name": "provider-pack", "namespace": "flux-system"},
		"spec": map[string]any{
			"interval":      "5m",
			"retryInterval": "1m",
			"path":          "${PROVIDER_OVERLAY_PATH:=./clusters/_template/providers/PROVIDER_OVERLAY_PATH-is-empty}",
			"components":    []any{"./overlay-check"},
			"prune":         true,
			"sourceRef":     map[string]any{"kind": "OCIRepository", "name": "catalog"},
			"dependsOn":     []any{map[string]any{"name": "bootstrap-secrets"}},
			"wait":          false,
			"postBuild": map[string]any{"substituteFrom": []any{
				map[string]any{"kind": "ConfigMap", "name": "sovereign-variables"},
				map[string]any{"kind": "ConfigMap", "name": "sovereign-release", "optional": true},
			}},
		},
	}
	for _, key := range []string{"apiVersion", "kind", "metadata"} {
		if !reflect.DeepEqual(doc[key], want[key]) {
			t.Errorf("%s: %s = %v, want %v", file, key, doc[key], want[key])
		}
	}
	spec, _ := doc["spec"].(map[string]any)
	wantSpec := want["spec"].(map[string]any)
	for key, w := range wantSpec {
		if !reflect.DeepEqual(spec[key], w) {
			t.Errorf("%s: spec.%s = %#v, want %#v", file, key, spec[key], w)
		}
	}
	for key := range spec {
		if _, pinned := wantSpec[key]; !pinned {
			t.Errorf("%s: spec.%s is not pinned by this test", file, key)
		}
	}
	if len(doc) != len(want) {
		t.Errorf("%s: %d top-level fields, want %d", file, len(doc), len(want))
	}
}
