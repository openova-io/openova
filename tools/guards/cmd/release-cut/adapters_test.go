package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tools/guards/internal/publishedcharts"
)

const (
	testRepo = "oci://ghcr.io/openova-io"
	seedFile = umbrellaDir + "/templates/catalog-seed/blueprints.yaml"
)

var chartVersionLine = regexp.MustCompile(`(?m)^version:[ \t]*(\S+)`)

// fakeTools is a chart registry on ghcr.io as helm, gh, cosign and syft see it: a package is the
// Chart.yaml it was made of, held in memory. git, python3 and bash start for real; bash with
// HELM_BIN a program that builds the dependencies the way `helm dependency build` does (an
// untracked charts/*.tgz and a rewritten Chart.lock), run through scripts/helm-dep.sh.
type fakeTools struct {
	packages    map[string]map[string][]byte // chart name, version: the Chart.yaml packaged
	pushes      map[string]int
	log         []string
	failAttest  int // the n-th attestation fails (0: none)
	attests     int
	syftVersion string
	noDigest    bool
	loggedOut   bool                       // the packages API answers 401 and the registry refuses the push
	readOnly    bool                       // a token that may read: the registry refuses every push
	noDelete    bool                       // the packages API refuses a delete
	pushFails   bool                       // the registry stores a push and its reply fails after (a timeout of the reply)
	probes      int                        // pushes to the scratch repository (probeChart), not counted in pushes
	cosigned    map[string][]string        // chart name: the tags cosign stored
	unlisted    map[string]map[string]bool // versions the list of a chart's tags leaves out
	onPackage   func(name, version string) // called after each helm package
	reader      string                     // what gh api ownci/capabilities prints; "" for an image without it
	noIDs       bool                       // the versions are listed as the repository's own runner lists them: the tags, no id
	unreadable  bool                       // the registry and the packages API answer every read with an error of the server
	lateTags    int                        // so many pushes are answered with lateTag, nothing stored under the version
	lateSigns   int                        // so many cosign calls are refused the package's pull token
}

// versionIDOf is the id the fake packages API gives a version.
func versionIDOf(name, version string) string {
	sum := sha256.Sum256([]byte(name + ":" + version))
	return strconv.FormatUint(uint64(binary.BigEndian.Uint32(sum[:4])), 10)
}

func newFakeTools() *fakeTools {
	return &fakeTools{
		packages: map[string]map[string][]byte{
			"bp-app":               {"1.0.0": []byte("apiVersion: v2\nname: bp-app\nversion: 1.0.0\n")},
			"bp-catalyst-platform": {"1.4.0": []byte("apiVersion: v2\nname: bp-catalyst-platform\nversion: 1.4.0\n")},
		},
		pushes:      map[string]int{},
		cosigned:    map[string][]string{},
		syftVersion: "1.43.0",
	}
}

// fakeHelmProg is the helm that scripts/helm-dep.sh runs (HELM_BIN): it builds the dependencies
// the way `helm dependency build` does and refuses every other command.
const fakeHelmProg = "#!/bin/sh\n" +
	`[ "$1 $2" = "dependency build" ] || { echo "fake helm: $*" >&2; exit 9; }` + "\n" +
	`mkdir -p "$3/charts" && printf 'dep\n' > "$3/charts/bp-app-1.0.0.tgz" && printf 'generated: "rebuilt"\n' >> "$3/Chart.lock"` + "\n"

// fakeHelmBin writes fakeHelmProg to a new file under TMPDIR (a folder of the tests) and returns it.
func fakeHelmBin() (string, error) {
	dir, err := os.MkdirTemp("", "fake-helm")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "helm")
	return bin, os.WriteFile(bin, []byte(fakeHelmProg), 0o700) // #nosec G306 -- a test program
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func nameVersion(text []byte) (string, string) {
	n, v := publishedcharts.NameLine.FindSubmatch(text), chartVersionLine.FindSubmatch(text)
	if n == nil || v == nil {
		return "", ""
	}
	return string(n[1]), string(v[1])
}

func (f *fakeTools) runner() runner {
	start := execRunner()
	return func(dir, name string, args ...string) (string, error) {
		f.log = append(f.log, name+" "+strings.Join(args, " "))
		switch name {
		case "helm":
			return f.helm(dir, args)
		case "gh":
			return f.gh(args)
		case "cosign":
			return f.cosign(args)
		case "syft":
			return f.syft(args)
		case "bash":
			if len(args) > 1 && args[0] == "-c" {
				bin, err := fakeHelmBin()
				if err != nil {
					return "", err
				}
				return start(dir, name, append([]string{"-c", "export HELM_BIN='" + bin + "' HELM_DEP_WAITS='0 0 0 0'; " + args[1]}, args[2:]...)...)
			}
		}
		return start(dir, name, args...)
	}
}

func (f *fakeTools) lookup(ref, version string) ([]byte, bool) {
	name, ok := strings.CutPrefix(ref, testRepo+"/")
	if !ok {
		return nil, false
	}
	text, ok := f.packages[name][version]
	return text, ok
}

func (f *fakeTools) helm(dir string, args []string) (string, error) {
	failed := errors.New("exit status 1")
	switch {
	case len(args) == 4 && args[0] == "package" && args[2] == "--destination":
		text, err := os.ReadFile(filepath.Clean(filepath.Join(dir, args[1], "Chart.yaml")))
		if err != nil {
			return "", err
		}
		if dependencies.Match(text) {
			if built, err := os.ReadDir(filepath.Join(dir, args[1], "charts")); err != nil || len(built) == 0 {
				return "Error: found in Chart.yaml, but missing in charts/ directory\n", failed
			}
		}
		name, version := nameVersion(text)
		if f.onPackage != nil {
			f.onPackage(name, version)
		}
		return "Successfully packaged chart\n", os.WriteFile(filepath.Join(args[3], name+"-"+version+".tgz"), text, 0o600)
	case len(args) == 3 && args[0] == "push" && args[2] == testRepo:
		if f.loggedOut {
			return "Error: unexpected status from POST request: 401 Unauthorized\n", failed
		}
		if f.readOnly {
			return "Error: denied: permission_denied: write_package\n", failed
		}
		text, err := os.ReadFile(filepath.Clean(args[1]))
		if err != nil {
			return "", err
		}
		name, version := nameVersion(text)
		if f.lateTags > 0 {
			f.lateTags--
			return "Error: failed to perform \"Tag\" on destination: " + digestOf(text) + ": not found\n", failed
		}
		if f.packages[name] == nil {
			f.packages[name] = map[string][]byte{}
		}
		f.packages[name][version] = text
		if name == probeChart {
			f.probes++
		} else {
			f.pushes[name]++
		}
		if f.pushFails {
			return "Error: failed to perform \"Push\" on destination: context deadline exceeded\n", failed
		}
		if f.noDigest {
			return "Pushed: ghcr.io/openova-io/" + name + ":" + version + "\n", nil
		}
		return fmt.Sprintf("Pushed: ghcr.io/openova-io/%s:%s\nDigest: %s\n", name, version, digestOf(text)), nil
	case len(args) == 5 && args[0] == "show" && args[1] == "chart" && args[3] == "--version":
		if f.unreadable {
			return "Error: unexpected status from HEAD request: 503 Service Unavailable\n", failed
		}
		if text, ok := f.lookup(args[2], args[4]); ok {
			return "Pulled: " + strings.TrimPrefix(args[2], "oci://") + ":" + args[4] + "\nDigest: " + digestOf(text) + "\n" + string(text), nil // as helm 3 says it
		}
		return "Error: " + strings.TrimPrefix(args[2], "oci://") + ":" + args[4] + ": not found\n", failed // as helm 3 says it
	case len(args) == 6 && args[0] == "pull" && args[2] == "--version" && args[4] == "--destination":
		text, ok := f.lookup(args[1], args[3])
		if !ok {
			return "Error: not found\n", failed
		}
		name := path.Base(args[1])
		if err := os.WriteFile(filepath.Join(args[5], name+"-"+args[3]+".tgz"), text, 0o600); err != nil {
			return "", err
		}
		return fmt.Sprintf("Pulled: ghcr.io/openova-io/%s:%s\nDigest: %s\n", name, args[3], digestOf(text)), nil
	}
	return "", fmt.Errorf("fake helm: unexpected %v", args)
}

// gh answers the packages API: the tags of a package's versions, each version's id (versionIDOf)
// with its tags, and the delete of a version or of a package. As GitHub's API does, it refuses to
// delete a package's last version, and answers 404 for a package it does not hold.
func (f *fakeTools) gh(args []string) (string, error) {
	if f.unreadable {
		return "gh: Service Unavailable (HTTP 503)\n", errors.New("exit status 1")
	}
	if f.loggedOut {
		return "gh: Bad credentials (HTTP 401)\n", errors.New("exit status 1")
	}
	if len(args) == 2 && args[0] == "api" && args[1] == tagReaderPath {
		if f.reader == "" {
			return "gh: Not Found (HTTP 404)\n", errors.New("exit status 1")
		}
		return f.reader + "\n", nil
	}
	const org = "/orgs/openova-io/packages/container/"
	if len(args) == 4 && args[0] == "api" && args[1] == "--method" && args[2] == "DELETE" && strings.HasPrefix(args[3], org) {
		if f.noDelete || f.readOnly {
			return "gh: Must have admin rights to Repository. (HTTP 403)\n", errors.New("exit status 1")
		}
		name, id, one := strings.Cut(strings.TrimPrefix(args[3], org), "/versions/")
		if one && !versionID.MatchString(id) {
			return "gh: Invalid request. (HTTP 422)\n", errors.New("exit status 1")
		}
		version := ""
		for v := range f.packages[name] {
			if versionIDOf(name, v) == id {
				version = v
			}
		}
		if _, held := f.packages[name][version]; one && !held || len(f.packages[name]) == 0 {
			return "gh: Not Found (HTTP 404)\n", errors.New("exit status 1")
		}
		if one && len(f.packages[name]) == 1 {
			return "gh: You cannot delete the last version of a package. You must delete the package instead. (HTTP 400)\n", errors.New("exit status 1")
		}
		if one {
			delete(f.packages[name], version)
		} else {
			delete(f.packages, name)
		}
		return "", nil
	}
	if len(args) == 5 && args[0] == "api" && args[2] == "--paginate" && args[3] == "--jq" && args[4] == `.[] | "\(.id) \(.metadata.container.tags | join(","))"` {
		name := strings.TrimSuffix(strings.TrimPrefix(args[1], org), "/versions")
		if len(f.packages[name]) == 0 {
			return "gh: Not Found (HTTP 404)\n", errors.New("exit status 1")
		}
		var out, tags []string
		for v := range f.packages[name] {
			out, tags = append(out, versionIDOf(name, v)+" "+v), append(tags, v)
		}
		sort.Strings(out)
		sort.Strings(tags)
		if f.noIDs {
			return "ownci: gh api answered by the runner from the registry's tag list\nnull " + strings.Join(tags, ",") + "\n", nil
		}
		return strings.Join(out, "\n") + "\n", nil
	}
	if len(args) != 5 || args[0] != "api" || args[2] != "--paginate" || args[3] != "--jq" || args[4] != ".[].metadata.container.tags[]?" {
		return "", fmt.Errorf("fake gh: unexpected %v", args)
	}
	name := strings.TrimSuffix(strings.TrimPrefix(args[1], org), "/versions")
	if len(f.packages[name]) == 0 {
		return "gh: Not Found (HTTP 404)\n", errors.New("exit status 1")
	}
	tags := append([]string{"sha256-" + strings.Repeat("0", 64) + ".sig"}, f.cosigned[name]...)
	for v := range f.packages[name] {
		if !f.unlisted[name][v] {
			tags = append(tags, v)
		}
	}
	sort.Strings(tags)
	return strings.Join(tags, "\n") + "\n", nil
}

// cosign accepts only a package the registry holds, by digest, and an attestation of a non-empty
// SBOM.
func (f *fakeTools) cosign(args []string) (string, error) {
	image := args[len(args)-1]
	name, digest, _ := strings.Cut(strings.TrimPrefix(image, "ghcr.io/openova-io/"), "@")
	held := false
	for _, text := range f.packages[name] {
		held = held || digestOf(text) == digest
	}
	if !held {
		return "", fmt.Errorf("fake cosign: %s is no package the registry holds", image)
	}
	if f.lateSigns > 0 {
		f.lateSigns--
		return "Error: signing [" + image + "]: accessing entity: GET https://ghcr.io/token?scope=repository%3Aopenova-io%2F" + name +
			"%3Apull&service=ghcr.io: UNAUTHORIZED: authentication required\n", errors.New("exit status 1")
	}
	sig, att := signedTags(digest)
	if args[0] != "attest" {
		f.cosigned[name] = append(f.cosigned[name], sig)
		return "", nil
	}
	f.attests++
	if f.attests == f.failAttest {
		return "", errors.New("fake cosign: the attestation failed")
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--predicate" {
			if st, err := os.Stat(args[i+1]); err != nil || st.Size() == 0 {
				return "", fmt.Errorf("fake cosign: no SBOM at %s", args[i+1])
			}
		}
	}
	f.cosigned[name] = append(f.cosigned[name], att)
	return "", nil
}

func (f *fakeTools) syft(args []string) (string, error) {
	if len(args) == 1 && args[0] == "version" {
		return "Application: syft\nVersion: " + f.syftVersion + "\n", nil
	}
	if len(args) == 3 && strings.HasPrefix(args[0], "file:") && args[1] == "-o" && strings.HasPrefix(args[2], "spdx-json=") {
		if _, err := os.Stat(strings.TrimPrefix(args[0], "file:")); err != nil {
			return "", err
		}
		return "", os.WriteFile(strings.TrimPrefix(args[2], "spdx-json="), []byte(`{"spdxVersion":"SPDX-2.3"}`+"\n"), 0o600)
	}
	return "", fmt.Errorf("fake syft: unexpected %v", args)
}

func (f *fakeTools) count(prefix string) int {
	n := 0
	for _, l := range f.log {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func slot(name, chart, version string) string {
	return "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: " + name +
		"\nspec:\n  chart:\n    spec:\n      chart: " + chart + "\n      version: " + version +
		"\n  values:\n    image:\n      version: 0.0.1\n"
}

func blueprint(name, version string) string {
	return "apiVersion: catalyst.openova.io/v1alpha1\nkind: Blueprint\nmetadata:\n  name: " + name + "\nspec:\n  version: " + version + "\n"
}

const e2eLock = "dependencies:\n- name: bp-app\n  repository: oci://ghcr.io/openova-io\n  version: 1.0.0\n" +
	"digest: sha256:0000000000000000000000000000000000000000000000000000000000000000\ngenerated: \"2026-12-01T00:00:00Z\"\n"

// catalogStub stands for scripts/generate-catalog.py: the seed lists every Blueprint's version.
const catalogStub = `import glob
import re

lines = []
for path in sorted(glob.glob("**/blueprint.yaml", recursive=True)):
    with open(path) as f:
        m = re.search(r"(?m)^  version:\s*(\S+)", f.read())
    lines.append("%s: %s\n" % (path, m.group(1)))
with open("` + seedFile + `", "w") as f:
    f.write("".join(lines))
`

// e2ePR is the pull request of the end-to-end cut: a change of the app chart, the umbrella with a
// dependency built from the registry and a tracked Chart.lock, the bootstrap-kit slots, the
// Blueprints and the catalogue seed with the scripts that write them.
func e2ePR(t *testing.T) map[string]string {
	t.Helper()
	lib, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "lib", "helm-dep-repos.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dep, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "helm-dep.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"scripts/helm-dep.sh":          string(dep),
		appDir + "/templates/app.yaml": "kind: ConfigMap\nmetadata: {}\n",
		umbrellaDir + "/Chart.yaml": "apiVersion: v2\nname: bp-catalyst-platform\nversion: 1.4.0\n" +
			"dependencies:\n  - name: bp-app\n    version: 1.0.0\n    repository: oci://ghcr.io/openova-io\n",
		umbrellaDir + "/Chart.lock":        e2eLock,
		seedFile:                           "platform/app/blueprint.yaml: 1.0.0\nproducts/catalyst/blueprint.yaml: 1.4.0\n",
		kitDir + "/10-app.yaml":            slot("app", "bp-app", "1.0.0"),
		kitDir + "/90-catalyst.yaml":       slot("catalyst", "bp-catalyst-platform", "1.4.0"),
		"platform/app/blueprint.yaml":      blueprint("bp-app", "1.0.0"),
		"products/catalyst/blueprint.yaml": blueprint("bp-catalyst-platform", "1.4.0"),
		"scripts/generate-catalog.py":      catalogStub,
		"scripts/lib/helm-dep-repos.sh":    string(lib),
	}
}

// cutE2E runs the batch command on the fixture against the fake registry, signing the charts with
// the release key and the commit with the checkout's SSH key (one is made when it has none), with a
// guard: the exit code and what it printed.
func cutE2E(t *testing.T, f *fixture, ft *fakeTools) (int, string) {
	t.Helper()
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	if mustGit(t, f.work, "config", "--default", "", "--get", "user.signingkey") == "" {
		f.writer(t)
	}
	old := tools
	tools = func() runner { return ft.runner() }
	oldLook := lookPath
	lookPath = func(prog string) (string, error) { return prog, nil }
	defer func() { tools, lookPath = old, oldLook }()
	var out bytes.Buffer
	code := run([]string{"batch", "-repo", f.work, "-time", cutTime, "-content-check", contentScript(t),
		"-registry", testRepo, "-sign-key", "env://RELEASE_KEY", "-guard", "true"}, &out, logWriter{t})
	return code, strings.TrimSpace(out.String())
}

func (f *fixture) atMain(t *testing.T, name string) string {
	t.Helper()
	mustGit(t, f.work, "fetch", "--quiet", "origin", "refs/heads/main")
	return mustGit(t, f.work, "show", "FETCH_HEAD:"+name)
}

// T4b through the command: a registry login that may not WRITE (logged out, or a token that may
// only read) stops the cut at its start check (exit 1), before any push, publish or attestation:
// the check's probe is a real push to the scratch repository, which such a login cannot make.
func TestRunBatchStartCheckRefusesALoggedOutRegistry(t *testing.T) {
	needTools(t, "bash")
	for _, tc := range []struct {
		name string
		set  func(*fakeTools)
	}{
		{"logged out", func(ft *fakeTools) { ft.loggedOut = true }},
		{"a read-only token", func(ft *fakeTools) { ft.readOnly = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := cutFixture(t, e2ePR(t), "1.0.0")
			ft := newFakeTools()
			tc.set(ft)
			code, out := cutE2E(t, f, ft)
			if code != 1 {
				t.Fatalf("exit %d (%q), want 1: the start check refuses", code, out)
			}
			if main, pending := f.ref(t, "main"), f.ref(t, "release/pending"); main != f.p || pending != f.d1 {
				t.Errorf("main %s, release/pending %s after the refusal; want %s, %s", main, pending, f.p, f.d1)
			}
			if len(ft.pushes) != 0 || ft.attests != 0 || ft.probes != 0 {
				t.Errorf("a refused cut pushed %v (%d probes) and attested %v", ft.pushes, ft.probes, ft.attests)
			}
		})
	}
}

// probeAt makes the start check's probe version that of the Unix second at, for the test.
func probeAt(t *testing.T, at int64) string {
	t.Helper()
	was := probeNow
	probeNow = func() time.Time { return time.Unix(at, 0) }
	t.Cleanup(func() { probeNow = was })
	return "0.0.0-probe." + strconv.FormatInt(at, 10)
}

// probesLeft are the versions the scratch repository holds, sorted.
func probesLeft(ft *fakeTools) []string {
	var left []string
	for v := range ft.packages[probeChart] {
		left = append(left, v)
	}
	sort.Strings(left)
	return left
}

// W4: the probe the start check writes never stays behind. It is deleted on every path once the
// push is tried (also a push that stored the version and then failed); when it is the package's
// only version the package is deleted (GitHub refuses to delete a last version, and so does the
// fake); a probe an earlier check left is deleted by the next check with its own, and a later
// probe (another check's, running now) is left to that check. A delete the API refuses is a note,
// not a refusal: the write was proven.
func TestOCIRegistryCheckWritesAndDeletesTheProbe(t *testing.T) {
	const at = 1766102400
	own := probeAt(t, at)
	earlier, later := "0.0.0-probe.1766102000", "0.0.0-probe.1766102999"
	seed := func(versions ...string) func(*fakeTools) {
		return func(ft *fakeTools) {
			ft.packages[probeChart] = map[string][]byte{}
			for _, v := range versions {
				ft.packages[probeChart][v] = []byte("name: " + probeChart + "\nversion: " + v + "\n")
			}
		}
	}
	pkgDelete := "gh api --method DELETE /orgs/openova-io/packages/container/" + probeChart
	for _, tc := range []struct {
		name      string
		set       func(*fakeTools)
		wantErr   bool
		wantNote  bool
		left      []string
		wantWhole bool // the delete asked for is of the package, not of a version of it
	}{
		{"the probe is the package's only version: the package is deleted", func(*fakeTools) {}, false, false, nil, true},
		{"a probe an earlier check left is deleted with this one", seed(earlier), false, false, nil, true},
		{"a later check's probe is left to it", seed(earlier, later), false, false, []string{later}, false},
		{"a push that stored the version and then failed: refused, the probe deleted", func(ft *fakeTools) { ft.pushFails = true }, true, false, nil, true},
		{"a delete refused: a note, the probe left to the next check", func(ft *fakeTools) { ft.noDelete = true }, false, true, []string{own}, true},
		{"a read-only token", func(ft *fakeTools) { ft.readOnly = true }, true, false, nil, false},
		{"logged out", func(ft *fakeTools) { ft.loggedOut = true }, true, false, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ft := newFakeTools()
			tc.set(ft)
			r := ociRegistry{repo: testRepo, org: "openova-io", tmp: t.TempDir(), run: ft.runner()}
			note, err := r.Check()
			if (err != nil) != tc.wantErr || (note != "") != tc.wantNote {
				t.Fatalf("Check() = %q, %v; want an error %v, a note %v", note, err, tc.wantErr, tc.wantNote)
			}
			if left := probesLeft(ft); strings.Join(left, " ") != strings.Join(tc.left, " ") {
				t.Errorf("probe versions left %q, want %q", left, tc.left)
			}
			if whole := slices.Contains(ft.log, pkgDelete); whole != tc.wantWhole {
				t.Errorf("the delete of the package asked for %v, want %v:\n%s", whole, tc.wantWhole, strings.Join(ft.log, "\n"))
			}
		})
	}

	// A cut stopped between the push and the delete, or a delete refused: the next start check
	// deletes the probe left behind.
	t.Run("the next check deletes the probe a refused delete left", func(t *testing.T) {
		ft := newFakeTools()
		ft.noDelete = true
		r := ociRegistry{repo: testRepo, org: "openova-io", tmp: t.TempDir(), run: ft.runner()}
		if note, err := r.Check(); err != nil || note == "" {
			t.Fatalf("Check() = %q, %v; want a note", note, err)
		}
		ft.noDelete = false
		probeAt(t, at+60)
		if note, err := r.Check(); err != nil || note != "" {
			t.Fatalf("the next Check() = %q, %v; want neither", note, err)
		}
		if left := probesLeft(ft); len(left) != 0 {
			t.Errorf("probe versions left %q after the next check, want none", left)
		}
	})
}

// TestRunBatchEndToEnd is the cut's steps through the batch command against a scratch remote and
// a registry: the pending image move applied, the charts released leaves first with the content
// hash in the package and not in the tree, signed and attested by digest, every lockstep site
// written, the dependencies built and left out of the commit, one commit on main, pending reset.
func TestRunBatchEndToEnd(t *testing.T) {
	needTools(t, "bash")
	f := cutFixture(t, e2ePR(t), "1.0.0")
	ft := newFakeTools()
	code, sha := cutE2E(t, f, ft)
	if code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if main := f.ref(t, "main"); sha != main || main == f.p {
		t.Fatalf("printed %s, main is %s (was %s)", sha, main, f.p)
	}
	if parent := mustGit(t, f.work, "rev-parse", sha+"^"); parent != f.p {
		t.Errorf("the cut is not one commit on the pull request: parent %s, want %s", parent, f.p)
	}
	if signed := mustGit(t, f.work, "cat-file", "commit", sha); !strings.Contains(signed, "-----BEGIN SSH SIGNATURE-----") {
		t.Errorf("the cut's commit is not signed:\n%s", signed)
	}
	f.wantPins(t, 0, "")
	for file, want := range map[string]string{
		appDir + "/values.yaml":            "tag: 1.2.4",
		appDir + "/Chart.yaml":             "version: 1.0.1",
		umbrellaDir + "/Chart.yaml":        "version: 1.4.1",
		kitDir + "/10-app.yaml":            "      chart: bp-app\n      version: 1.0.1\n  values:\n    image:\n      version: 0.0.1",
		kitDir + "/90-catalyst.yaml":       "      chart: bp-catalyst-platform\n      version: 1.4.1\n  values:\n    image:\n      version: 0.0.1",
		"platform/app/blueprint.yaml":      "spec:\n  version: 1.0.1",
		"products/catalyst/blueprint.yaml": "spec:\n  version: 1.4.1",
		seedFile:                           "platform/app/blueprint.yaml: 1.0.1\nproducts/catalyst/blueprint.yaml: 1.4.1",
		umbrellaDir + "/Chart.lock":        strings.TrimSpace(e2eLock),
	} {
		got := f.atMain(t, file)
		if !strings.Contains(got, want) {
			t.Errorf("%s on main:\n%s\nwant %q", file, got, want)
		}
		if strings.Contains(got, hashAnnotation) {
			t.Errorf("%s on main carries %s", file, hashAnnotation)
		}
	}
	if built := mustGit(t, f.work, "ls-tree", "-r", "--name-only", sha, "--", umbrellaDir+"/charts"); built != "" {
		t.Errorf("the built dependencies are in the commit: %s", built)
	}
	pushed := map[string]int{}
	for i, l := range ft.log {
		if strings.HasPrefix(l, "helm push ") && !strings.HasPrefix(path.Base(strings.Fields(l)[2]), probeChart+"-") {
			pushed[path.Base(strings.Fields(l)[2])] = i
		}
	}
	if ft.probes != 1 || len(ft.packages[probeChart]) != 0 {
		t.Errorf("the start check wrote %d probes and left %v, want one, deleted", ft.probes, ft.packages[probeChart])
	}
	if a, u := pushed["bp-app-1.0.1.tgz"], pushed["bp-catalyst-platform-1.4.1.tgz"]; len(pushed) != 2 || a >= u {
		t.Errorf("pushed %v, want bp-app 1.0.1 then bp-catalyst-platform 1.4.1", pushed)
	}
	for name, version := range map[string]string{"bp-app": "1.0.1", "bp-catalyst-platform": "1.4.1"} {
		text := ft.packages[name][version]
		if ft.pushes[name] != 1 || !hashLine.Match(text) {
			t.Errorf("%s %s: pushed %d times, want once with the content hash:\n%s", name, version, ft.pushes[name], text)
		}
		image := "ghcr.io/openova-io/" + name + "@" + digestOf(text)
		if n := ft.count("cosign sign --yes --key env://RELEASE_KEY --tlog-upload=false " + image); n != 1 {
			t.Errorf("%s signed %d times with the release key, want once", image, n)
		}
		attested := 0
		for _, l := range ft.log {
			if strings.HasPrefix(l, "cosign attest --yes --key env://RELEASE_KEY --tlog-upload=false --type spdxjson --predicate ") && strings.HasSuffix(l, " "+image) {
				attested++
			}
		}
		if attested != 1 {
			t.Errorf("%s attested %d times, want once", image, attested)
		}
	}
}

// TestRunBatchEndToEndRerunAfterAttestFails is a cut that stopped after the app's push, before its
// attestation: main does not move; the next run uses the pushed version again, signs and attests
// it, pushes it no second time and writes the commit a clean cut writes.
func TestRunBatchEndToEndRerunAfterAttestFails(t *testing.T) {
	needTools(t, "bash")
	clean, cleanTools := cutFixture(t, e2ePR(t), "1.0.0"), newFakeTools()
	if code, _ := cutE2E(t, clean, cleanTools); code != 0 {
		t.Fatalf("the clean cut: exit %d", code)
	}
	f := cutFixture(t, e2ePR(t), "1.0.0")
	mustGit(t, f.work, "config", "gpg.format", "ssh")
	mustGit(t, f.work, "config", "user.signingkey", mustGit(t, clean.work, "config", "user.signingkey"))
	writeFile(t, f.work, signersFile, mustGit(t, clean.work, "show", "origin/main:"+signersFile)+"\n")
	f.p = commitAll(t, f.work, "chore: the release writer's key")
	mustGit(t, f.work, "push", "--quiet", "origin", "main")
	ft := newFakeTools()
	ft.failAttest = 1
	if code, _ := cutE2E(t, f, ft); code != 2 {
		t.Fatalf("exit %d after the failed attestation, want 2", code)
	}
	if main := f.ref(t, "main"); main != f.p {
		t.Fatalf("main moved to %s on a failed cut", main)
	}
	if ft.pushes["bp-app"] != 1 || ft.pushes["bp-catalyst-platform"] != 0 {
		t.Fatalf("pushed %v before the failure, want bp-app once", ft.pushes)
	}
	ft.failAttest, ft.log = 0, nil
	code, sha := cutE2E(t, f, ft)
	if code != 0 || sha != clean.ref(t, "main") {
		t.Fatalf("the rerun: exit %d, %s; want 0 and the clean cut's %s", code, sha, clean.ref(t, "main"))
	}
	if ft.pushes["bp-app"] != 1 || ft.pushes["bp-catalyst-platform"] != 1 {
		t.Errorf("pushed %v, want each chart once", ft.pushes)
	}
	if n := ft.count("helm pull " + testRepo + "/bp-app --version 1.0.1 "); n != 1 {
		t.Errorf("the version used again was pulled %d times to be signed, want once", n)
	}
	if n := ft.count("cosign attest "); n != 2 {
		t.Errorf("%d attestations in the rerun, want the app's and the umbrella's", n)
	}
}

func TestNewOCIRegistry(t *testing.T) {
	for _, c := range []struct {
		repo, key    string
		keyless, dry bool
		ok           bool
	}{
		{testRepo, "env://RELEASE_KEY", false, false, true},
		{testRepo, "", true, false, true},
		{testRepo, "", false, false, false},
		{"https://ghcr.io/openova-io", "k", false, false, false},
		{"oci://docker.io/openova-io", "k", false, false, false},
		{"oci://ghcr.io/openova-io/charts", "k", false, false, false},
		{"oci://ghcr.io/", "k", false, false, false},
		// A dry cut only reads the registry: it needs no way to sign, and its name is still checked.
		{testRepo, "", false, true, true},
		{"oci://docker.io/openova-io", "", false, true, false},
	} {
		r, err := newOCIRegistry(c.repo, c.key, c.keyless, c.dry, "syft", t.TempDir(), nil)
		if (err == nil) != c.ok {
			t.Errorf("newOCIRegistry(%q, %q, keyless %v, dry %v): %v, want ok %v", c.repo, c.key, c.keyless, c.dry, err, c.ok)
		}
		if err == nil && c.dry && (r.signKey != "" || r.keyless) {
			t.Errorf("newOCIRegistry(%q, dry): signKey %q, keyless %v; a dry cut holds no way to sign", c.repo, r.signKey, r.keyless)
		}
	}
}

func TestOCIRegistryList(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, appDir+"/Chart.yaml", "apiVersion: v2\nname: bp-app\nversion: 1.0.0\n")
	writeFile(t, dir, "platform/new/chart/Chart.yaml", "apiVersion: v2\nname: bp-new\nversion: 0.1.0\n")
	ft := newFakeTools()
	hash := strings.Repeat("ab", 32)
	ft.packages["bp-app"]["1.0.10"] = []byte("name: bp-app\nversion: 1.0.10\nannotations:\n  openova.io/content-hash: \"" + hash + "\"\n")
	ft.packages["bp-app"]["1.0.9"] = []byte("name: bp-app\nversion: 1.0.9\nannotations:\n  openova.io/content-hash: \"" + strings.Repeat("cd", 32) + "\"\n")
	reg := ociRegistry{repo: testRepo, org: "openova-io", run: ft.runner()}
	list, err := reg.List(dir, appDir)
	if err != nil {
		t.Fatal(err)
	}
	want := []published{{"1.0.0", ""}, {"1.0.10", hash}, {"1.0.9", ""}}
	if fmt.Sprint(list) != fmt.Sprint(want) {
		t.Errorf("List = %v, want %v (the signature tag left out, the hash of the highest only)", list, want)
	}
	if n := ft.count("helm show chart "); n != 1 {
		t.Errorf("%d charts read, want the highest only", n)
	}
	if list, err := reg.List(dir, "platform/new/chart"); err != nil || list != nil {
		t.Errorf("a chart never published: %v, %v; want none and no error", list, err)
	}
	reg.run = func(string, string, ...string) (string, error) { return "HTTP 401", errors.New("exit status 1") }
	if _, err := reg.List(dir, appDir); err == nil {
		t.Error("a failed listing is no error")
	}
}

// A container image pushed under a chart's name is a version tag that helm cannot read as a chart:
// it is no version of the chart. Any other failure of helm is an error.
func TestOCIRegistryListForeignTag(t *testing.T) {
	const image = "Error: manifest does not contain minimum number of descriptors (2), descriptors found: 0"
	hash := strings.Repeat("ab", 32)
	chart := []published{{"0.5.44", hash}}
	for _, c := range []struct {
		name    string
		chart   bool              // the package holds the chart 0.5.44
		fails   map[string]string // the tags helm fails on and what it says
		want    []published
		wantErr bool
	}{
		{"an image above the chart", true, map[string]string{"0.9.7": image}, chart, false},
		{"two images above the chart", true, map[string]string{"0.9.7": image, "0.9.9": image}, chart, false},
		{"an image and no chart", false, map[string]string{"0.9.7": image}, nil, false},
		{"any other failure", true, map[string]string{"0.9.7": "Error: context deadline exceeded"}, nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, appDir+"/Chart.yaml", "apiVersion: v2\nname: bp-app\nversion: 0.5.44\n")
			ft := newFakeTools() // its package listing holds a signature tag as well
			ft.packages["bp-app"] = map[string][]byte{}
			if c.chart {
				ft.packages["bp-app"]["0.5.44"] = []byte("name: bp-app\nversion: 0.5.44\nannotations:\n  openova.io/content-hash: \"" + hash + "\"\n")
			}
			for tag := range c.fails {
				ft.packages["bp-app"][tag] = nil
			}
			tools := ft.runner()
			var log bytes.Buffer
			reg := ociRegistry{repo: testRepo, org: "openova-io", log: &log, run: func(dir, name string, args ...string) (string, error) {
				out, err := tools(dir, name, args...)
				if says := c.fails[args[len(args)-1]]; name == "helm" && says != "" {
					return says, errors.New("exit status 1: " + says)
				}
				return out, err
			}}
			list, err := reg.List(dir, appDir)
			if c.wantErr {
				if err == nil || !strings.Contains(err.Error(), c.fails["0.9.7"]) || list != nil || log.Len() != 0 {
					t.Errorf("List = %v, %v, log %q; want helm's failure and nothing left out", list, err, log.String())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(list) != fmt.Sprint(c.want) {
				t.Errorf("List = %v, want %v", list, c.want)
			}
			if n, want := ft.count("helm show chart "), len(c.fails)+len(c.want); n != want {
				t.Errorf("%d tags read, want %d: from the highest down to the first chart", n, want)
			}
			for tag := range c.fails {
				if !strings.Contains(log.String(), "bp-app "+tag+" ") {
					t.Errorf("the log %q does not name the package and the tag %s", log.String(), tag)
				}
			}
			if version, reused := chooseVersion(list, "0.5.44", strings.Repeat("cd", 32)); version != "0.5.45" || reused {
				t.Errorf("chooseVersion = %s, %v; want 0.5.45, false", version, reused)
			}
		})
	}
}

func TestOCIRegistryPublishLeavesTheCheckout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustGit(t, dir, "init", "--quiet")
	pr := e2ePR(t)
	for _, name := range []string{umbrellaDir + "/Chart.yaml", umbrellaDir + "/Chart.lock", "scripts/lib/helm-dep-repos.sh", "scripts/helm-dep.sh"} {
		writeFile(t, dir, name, pr[name])
	}
	commitAll(t, dir, "umbrella")
	ft := newFakeTools()
	ft.noDigest = true
	reg := ociRegistry{repo: testRepo, org: "openova-io", signKey: "env://RELEASE_KEY", syft: "syft", tmp: t.TempDir(), run: ft.runner()}
	delete(ft.packages, "bp-catalyst-platform") // never published
	err := reg.Publish(dir, umbrellaDir, "1.4.0", strings.Repeat("ef", 32))
	if err == nil || !strings.Contains(err.Error(), "printed no digest") {
		t.Fatalf("Publish = %v, want the missing digest", err)
	}
	if !hashLine.Match(ft.packages["bp-catalyst-platform"]["1.4.0"]) {
		t.Errorf("the package carries no content hash:\n%s", ft.packages["bp-catalyst-platform"]["1.4.0"])
	}
	if status := mustGit(t, dir, "status", "--porcelain", "--untracked-files=no"); status != "" {
		t.Errorf("Publish changed the checkout:\n%s", status)
	}
	if ft.count("cosign ") != 0 {
		t.Error("a package with no digest was signed")
	}
}

func TestOCIRegistrySign(t *testing.T) {
	ft := newFakeTools()
	text := ft.packages["bp-app"]["1.0.0"]
	image := "ghcr.io/openova-io/bp-app@" + digestOf(text)
	keySign := "cosign sign --yes --key env://RELEASE_KEY --tlog-upload=false " + image
	for _, c := range []struct {
		key     string
		keyless bool
		signs   []string
		attest  string
	}{
		{"", true, []string{"cosign sign --yes " + image}, "cosign attest --yes --type spdxjson --predicate "},
		{"env://RELEASE_KEY", false, []string{keySign}, "cosign attest --yes --key env://RELEASE_KEY --tlog-upload=false --type spdxjson --predicate "},
		{"env://RELEASE_KEY", true, []string{"cosign sign --yes " + image, keySign}, "cosign attest --yes --type spdxjson --predicate "},
	} {
		ft.log = nil
		tmp := t.TempDir()
		tgz := filepath.Join(tmp, "bp-app-1.0.0.tgz")
		writeFile(t, tmp, "bp-app-1.0.0.tgz", string(text))
		reg := ociRegistry{repo: testRepo, org: "openova-io", signKey: c.key, keyless: c.keyless, syft: "syft", tmp: tmp, run: ft.runner()}
		if err := reg.sign(image, tgz); err != nil {
			t.Fatal(err)
		}
		var signs []string
		for _, l := range ft.log {
			if strings.HasPrefix(l, "cosign sign ") {
				signs = append(signs, l)
			}
		}
		if fmt.Sprint(signs) != fmt.Sprint(c.signs) || ft.count(c.attest) != 1 || ft.count("cosign attest ") != 1 {
			t.Errorf("key %q keyless %v: %q", c.key, c.keyless, ft.log)
		}
	}
	ft.log, ft.syftVersion = nil, "1.42.0"
	tmp := t.TempDir()
	writeFile(t, tmp, "bp-app-1.0.0.tgz", string(text))
	reg := ociRegistry{repo: testRepo, org: "openova-io", signKey: "env://RELEASE_KEY", syft: "syft", tmp: tmp, run: ft.runner()}
	if err := reg.sign(image, filepath.Join(tmp, "bp-app-1.0.0.tgz")); err == nil || ft.count("cosign attest ") != 0 {
		t.Errorf("syft 1.42.0: %v, %q; want a refusal before the attestation", err, ft.log)
	}
}

func TestAnnotate(t *testing.T) {
	h1, h2 := strings.Repeat("1", 64), strings.Repeat("2", 64)
	entry := "openova.io/content-hash: \"" + h2 + "\""
	for _, c := range []struct{ in, want string }{
		{"name: a\nversion: 1.0.0\n", "name: a\nversion: 1.0.0\nannotations:\n  " + entry + "\n"},
		{"name: a\nversion: 1.0.0", "name: a\nversion: 1.0.0\nannotations:\n  " + entry + "\n"},
		{"name: a\nannotations:\n    category: x\nversion: 1.0.0\n", "name: a\nannotations:\n    " + entry + "\n    category: x\nversion: 1.0.0\n"},
		{"name: a\nannotations: # labels\n  openova.io/content-hash: \"" + h1 + "\"\n  category: x\n", "name: a\nannotations: # labels\n  " + entry + "\n  category: x\n"},
	} {
		got, err := annotate([]byte(c.in), h2)
		if err != nil || string(got) != c.want {
			t.Errorf("annotate(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	var r refusal
	if _, err := annotate([]byte("name: a\nannotations: {category: x}\n"), h2); !errors.As(err, &r) {
		t.Errorf("inline annotations: %v, want a refusal", err)
	}
}

// TestSitesPrintsTheTableTheWriterUses: `release-cut sites` prints the one table of the lockstep
// sites (the guard of #5583 reads it), and the writer moves the kit and Blueprint sites at the
// paths of that output and runs the generator it names, which writes the three catalogue sites.
func TestSitesPrintsTheTableTheWriterUses(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"sites"}, &out, &errb); code != 0 {
		t.Fatalf("sites: exit %d, %s", code, errb.String())
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		name, p, ok := strings.Cut(line, "\t")
		if !ok || got[name] != "" {
			t.Fatalf("line %q is not a new name<TAB>path", line)
		}
		got[name] = p
	}
	for _, name := range []string{"kit", "blueprint", "generator", "seed", "catalog-json", "catalog-ts"} {
		if got[name] == "" {
			t.Errorf("sites lacks %s: %q", name, out.String())
		}
	}
	w := t.TempDir()
	writeFile(t, w, appDir+"/Chart.yaml", "apiVersion: v2\nname: bp-app\nversion: 1.0.1\n")
	writeFile(t, w, got["kit"]+"/10-app.yaml", slot("app", "bp-app", "1.0.0"))
	writeFile(t, w, path.Dir(appDir)+"/"+got["blueprint"], blueprint("bp-app", "1.0.0"))
	var ran []string
	s := treeSites{run: func(_, name string, args ...string) (string, error) {
		ran = append(ran, name+" "+strings.Join(args, " "))
		return "", nil
	}}
	if err := s.Write(w, appDir, "1.0.1"); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ran) != fmt.Sprint([]string{"python3 " + got["generator"]}) {
		t.Errorf("the writer ran %q, the table names %s", ran, got["generator"])
	}
	for p, want := range map[string]string{
		got["kit"] + "/10-app.yaml":               slot("app", "bp-app", "1.0.1"),
		path.Dir(appDir) + "/" + got["blueprint"]: blueprint("bp-app", "1.0.1"),
	} {
		if b, err := os.ReadFile(filepath.Clean(filepath.Join(w, filepath.FromSlash(p)))); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v", p, b, err)
		}
	}
}

func TestPinSlot(t *testing.T) {
	s := slot("app", "bp-app", "1.0.0")
	moved := slot("app", "bp-app", "1.0.1")
	for _, c := range []struct {
		name, text, want string
		refused          bool
	}{
		{"a lower pin moves", s, moved, false},
		{"a quoted pin with a comment moves", strings.Replace(s, "version: 1.0.0", "version: \"1.0.0\" # pinned", 1), moved, false},
		{"a higher pin stays", slot("app", "bp-app", "1.2.0"), slot("app", "bp-app", "1.2.0"), false},
		{"an equal pin stays", moved, moved, false},
		{"another chart's slot stays", slot("x", "bp-other", "0.1.0"), slot("x", "bp-other", "0.1.0"), false},
		{"indent drift", strings.Replace(s, "      chart: bp-app", "        chart: bp-app", 1), "", true},
		{"no pin in the chart block", "spec:\n  chart:\n    spec:\n      chart: bp-app\n  values:\n      version: 0.0.1\n", "", true},
		{"no chart block", "spec:\n      chart: bp-app\n      version: 1.0.0\n", "", true},
	} {
		got, err := pinSlot(c.text, "bp-app", "1.0.1")
		var r refusal
		if c.refused != errors.As(err, &r) || (!c.refused && (err != nil || got != c.want)) {
			t.Errorf("%s: %q, %v", c.name, got, err)
		}
	}
}

func TestWriteBlueprint(t *testing.T) {
	for _, c := range []struct {
		name, file, text, want string
		refused                bool
	}{
		{"the Blueprint folder", "platform/app/blueprint.yaml", blueprint("bp-app", "1.0.0"), blueprint("bp-app", "1.0.1"), false},
		{"the chart folder", appDir + "/blueprint.yaml", blueprint("bp-app", "1.0.0"), blueprint("bp-app", "1.0.1"), false},
		{"a higher version stays", "platform/app/blueprint.yaml", blueprint("bp-app", "2.0.0"), blueprint("bp-app", "2.0.0"), false},
		{"not a Blueprint", "platform/app/blueprint.yaml", "kind: ConfigMap\nspec:\n  version: 1.0.0\n", "kind: ConfigMap\nspec:\n  version: 1.0.0\n", false},
		{"no version", "platform/app/blueprint.yaml", "kind: Blueprint\nspec: {}\n", "kind: Blueprint\nspec: {}\n", true},
	} {
		dir := t.TempDir()
		writeFile(t, dir, c.file, c.text)
		err := writeBlueprint(dir, appDir, "1.0.1")
		got, rerr := os.ReadFile(filepath.Clean(filepath.Join(dir, c.file)))
		var r refusal
		if rerr != nil || c.refused != errors.As(err, &r) || (!c.refused && err != nil) || string(got) != c.want {
			t.Errorf("%s: %q, %v", c.name, got, err)
		}
	}
}
