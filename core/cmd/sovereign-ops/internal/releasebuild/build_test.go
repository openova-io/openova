package releasebuild

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// fixture is the source tree of tests/fixtures/release. Its charts/ folder
// is what the stand-in registry serves; it is not committed to the test's
// repository.
const fixture = "../../../../../tests/fixtures/release"

func dg(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// readFile reads a file the test or the build wrote; a missing file reads empty.
func readFile(p string) []byte {
	b, _ := os.ReadFile(p) // #nosec G304 -- a file of the test
	return b
}

// randomPackage is the one OpenTofu provider package the fixture lists, at its origin.
// randomByDigest is where the workflow publishes the same package by its digest.
const (
	randomDigest   = "20534f2f67c1cf6749f10eabeab642eae08deccf85bf532674fbf4c7e4a22c0e"
	randomPackage  = "ghcr.io/openova-io/tofu-providers-2/hashicorp/random:3.9.1@sha256:" + randomDigest
	randomByDigest = "ghcr.io/openova-io/tofu-providers/hashicorp/random:digest-" + randomDigest + "@sha256:" + randomDigest
)

// registry is the stand-in registry: every reference the fixture names, and
// its digest.
func registry() map[string]string {
	return map[string]string{
		"ghcr.io/openova-io/bp-alpha:1.0.0": dg("a"), "ghcr.io/openova-io/bp-beta:2.0.0": dg("b"),
		"ghcr.io/openova-io/bp-gamma:0.3.0": dg("c"), "docker.io/fixture/alpha:1.2.3": dg("1"),
		"quay.io/fixture/standby:4.5": dg("2"), "registry.k8s.io/fixture/beta:2.0.0@" + dg("b"): dg("b"),
		"ghcr.io/openova-io/openova/beta-worker:0.4.0": dg("3"), "ghcr.io/fixture/gamma:0.3.0": dg("4"),
		"ghcr.io/openova-io/openova/sovereign-ops:abc1234": dg("5"),
		// The fixture names it below the parent's project of docker.io.
		"docker.io/library/busybox:1.36":                   dg("6"),
		"xpkg.upbound.io/upbound/provider-opentofu:v1.0.0": dg("7"),
		randomPackage: "sha256:" + randomDigest, randomByDigest: "sha256:" + randomDigest,
	}
}

// testDeps resolves with reg, fetches charts from the folder charts and
// renders with the helm on the PATH.
func testDeps(reg map[string]string, charts string) deps {
	return deps{
		resolve: func(_ context.Context, r ref) (string, error) {
			if d, ok := reg[r.String()]; ok {
				return d, nil
			}
			return "", fmt.Errorf("%s: %w", r, imageorigin.ErrNotHeld)
		},
		fetch: func(_ context.Context, r ref, dst string) (string, error) {
			out := filepath.Join(dst, path.Base(r.Repo))
			return out, copyTree(filepath.Join(charts, path.Base(r.Repo)+"-"+r.Tag), out, "")
		},
		render: helmTemplate("helm"),
		download: func(_ context.Context, url string) ([]byte, error) {
			return []byte("the file at " + url + "\n"), nil
		},
		platforms: func(context.Context, ref, string) ([]string, error) { return nodePlatforms, nil },
	}
}

// copyTree copies src to dst, without the top folder skip.
func copyTree(src, dst, skip string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(src, p)
		switch {
		case err != nil:
			return err
		case rel == skip:
			return filepath.SkipDir
		case d.IsDir():
			return os.MkdirAll(filepath.Join(dst, rel), 0o750)
		}
		b, err := os.ReadFile(p) // #nosec G304 -- a file of the fixture
		if err == nil {
			err = os.WriteFile(filepath.Join(dst, rel), b, 0o600)
		}
		return err
	})
}

// fixtureRepo commits the fixture without charts/ into a new repository,
// makes the checkout read-only, and returns the checkout and the commit.
func fixtureRepo(t *testing.T) (string, string) {
	t.Helper()
	return fixtureRepoWith(t, func(string) {})
}

// fixtureRepoWith is fixtureRepo of the fixture as edit left it.
func fixtureRepoWith(t *testing.T, edit func(dir string)) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "src")
	if err := copyTree(fixture, dir, "charts"); err != nil {
		t.Fatal(err)
	}
	edit(dir)
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- git with the arguments of the test
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE=2026-11-30T12:00:00Z", "GIT_COMMITTER_DATE=2026-11-30T12:00:00Z",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "fixture")
	setMode := func(dirMode, fileMode os.FileMode) {
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				err = os.Chmod(p, dirMode)
			} else if err == nil {
				err = os.Chmod(p, fileMode)
			}
			return err
		})
	}
	setMode(0o555, 0o444)
	t.Cleanup(func() { setMode(0o755, 0o644) })
	return dir, git("rev-parse", "HEAD")
}

func runBuild(t *testing.T, repo, sha, out string, d deps) ([]string, error) {
	t.Helper()
	return mainWith(context.Background(), []string{"--repo", repo, "--commit", sha, "--version", "1.4.0", "--out", out}, io.Discard, d)
}

func readRelease(t *testing.T, out string) *release.Release {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(out, "release.yaml")) // #nosec G304 -- the output of the build
	r, perr := release.Parse(b)
	if err != nil || perr != nil {
		t.Fatalf("release.yaml: %v %v\n%s", err, perr, b)
	}
	return r
}

// artifact returns the manifest digest that oci/index.json names for name,
// after checking that its blob hashes to it, and the files of its layer.
func artifact(t *testing.T, out, name string) (string, string) {
	t.Helper()
	blob := func(d string) []byte {
		b, err := os.ReadFile(filepath.Join(out, "oci", "blobs", "sha256", strings.TrimPrefix(d, "sha256:"))) // #nosec G304 -- a blob the build wrote
		sum := sha256.Sum256(b)
		if err != nil || "sha256:"+hex.EncodeToString(sum[:]) != d {
			t.Fatalf("the blob %s is not that digest: %v", d, err)
		}
		return b
	}
	var idx struct{ Manifests []descriptor }
	b := readFile(filepath.Join(out, "oci", "index.json"))
	_ = json.Unmarshal(b, &idx)
	for _, m := range idx.Manifests {
		var man struct{ Layers []descriptor }
		if m.Annotations[refAnnotation] != name {
			continue
		}
		if json.Unmarshal(blob(m.Digest), &man) != nil || len(man.Layers) != 1 || man.Layers[0].MediaType != fluxContent {
			t.Fatalf("%s is not a Flux artifact", name)
		}
		zr, err := gzip.NewReader(bytes.NewReader(blob(man.Layers[0].Digest)))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		tr := tar.NewReader(zr)
		for h, err := tr.Next(); err == nil; h, err = tr.Next() {
			names = append(names, h.Name)
		}
		return m.Digest, strings.Join(names, " ")
	}
	t.Fatalf("oci/index.json names no %s: %s", name, b)
	return "", ""
}

// TestBuildListsEveryKitChart: release.yaml lists every chart that a
// HelmRelease of the fixture's kit or a Blueprint pins, every image of their
// renderings with each value set, of a chart annotation and of the kit's
// manifests, the Crossplane package, the OpenTofu provider and the provider
// pack, at the paths of the node registry rule; the kit artifact holds the
// generated sovereign-release.yaml; the read-only checkout is left as it was.
func TestBuildListsEveryKitChart(t *testing.T) {
	repo, sha := fixtureRepo(t)
	snapshot := func() string {
		var b strings.Builder
		_ = filepath.WalkDir(repo, func(p string, d fs.DirEntry, err error) error {
			if info, ierr := d.Info(); err == nil && ierr == nil {
				fmt.Fprintf(&b, "%s %v %d %d\n", p, info.Mode(), info.Size(), info.ModTime().UnixNano())
			}
			return err
		})
		return b.String()
	}
	before := snapshot()
	out := filepath.Join(t.TempDir(), "out")
	evidence, err := runBuild(t, repo, sha, out, testDeps(registry(), filepath.Join(fixture, "charts")))
	if err != nil {
		t.Fatal(err)
	}
	if after := snapshot(); after != before || !strings.Contains(before, "bootstrap-kit/01-bp-alpha.yaml") {
		t.Errorf("the checkout changed:\n%s\n%s", before, after)
	}
	r := readRelease(t, out)
	packDigest, packFiles := artifact(t, out, "openova-io/provider-packs/example:1.4.0")
	node := func(name string) string { return rawArtifact(t, out, "openova-io/node-artifacts/"+name) }
	got, sources := map[string]bool{}, map[string]string{}
	var rows []string
	for _, a := range r.Artifacts {
		rows = append(rows, a.Kind+" "+a.Path+" "+a.Digest+" "+strings.Join(a.Tags, ","))
		got[a.Kind+" "+a.Path+" "+strings.Join(a.Tags, ",")] = true
		if a.Source != "" {
			sources[a.Path] = a.Source
		}
	}
	// Every image of the fixture is one of a registry with a project, also the
	// one it names at the parent: the parent is no source.
	if len(sources) != 0 {
		t.Errorf("sources %v, want none", sources)
	}
	want := []string{
		"chart openova-io/bp-alpha " + dg("a") + " 1.0.0", "chart openova-io/bp-beta " + dg("b") + " 2.0.0",
		"chart openova-io/bp-gamma " + dg("c") + " 0.3.0",
		"node-artifact openova-io/node-artifacts/cilium-chart " + node("cilium-chart:1.0.1") + " 1.0.1",
		"node-artifact openova-io/node-artifacts/flux-install " + node("flux-install:v2.1.0") + " v2.1.0",
		"node-artifact openova-io/node-artifacts/gateway-api-experimental-install " + node("gateway-api-experimental-install:v1.2.0") + " v1.2.0",
		"node-artifact openova-io/node-artifacts/helm " + node("helm:v3.1.0") + " v3.1.0",
		"node-artifact openova-io/node-artifacts/k3s " + node("k3s:v1.32.9-k3s1") + " v1.32.9-k3s1",
		"node-artifact openova-io/node-artifacts/k3s-install " + node("k3s-install:v1.32.9-k3s1") + " v1.32.9-k3s1",
		"image openova-io/openova/beta-worker " + dg("3") + " 0.4.0",
		"image openova-io/openova/sovereign-ops " + dg("5") + " abc1234", "provider-pack openova-io/provider-packs/example " + packDigest + " 1.4.0",
		"tofu-provider openova-io/tofu-providers-2/hashicorp/random sha256:20534f2f67c1cf6749f10eabeab642eae08deccf85bf532674fbf4c7e4a22c0e 3.9.1",
		"image proxy-dockerhub/fixture/alpha " + dg("1") + " 1.2.3", "image proxy-dockerhub/library/busybox " + dg("6") + " 1.36",
		"image proxy-ghcr/fixture/gamma " + dg("4") + " 0.3.0", "image proxy-k8s/fixture/beta " + dg("b") + " 2.0.0",
		"image proxy-quay/fixture/standby " + dg("2") + " 4.5", "xpkg proxy-xpkg/upbound/provider-opentofu " + dg("7") + " v1.0.0",
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("artifacts:\n got %q\nwant %q", rows, want)
	}
	// Every chart pin of the kit, read from the fixture here, is listed.
	pins := 0
	kitFiles, _ := filepath.Glob(filepath.Join(fixture, kitDir, "bootstrap-kit", "*.yaml"))
	for _, f := range kitFiles {
		b := readFile(f)
		for _, m := range regexp.MustCompile(`(?m)^ +chart: (\S+)\n +version: (\S+)$`).FindAllStringSubmatch(string(b), -1) {
			if pins++; !got["chart openova-io/"+m[1]+" "+m[2]] {
				t.Errorf("the kit pins %s %s and release.yaml does not list it", m[1], m[2])
			}
		}
	}
	kitDigest, kitFiles2 := artifact(t, out, "openova-io/release/catalyst-kit:1.4.0")
	if pins != 2 || r.Version != "1.4.0" || r.Channel != "stable" || strings.Join(r.UpgradeFrom, "|") != ">=1.0.0 <1.4.0" ||
		r.Kubernetes != (release.Kubernetes{Minimum: "v1.32.9", Maximum: "v1.32.99"}) || r.Kit != (release.Kit{Path: "openova-io/release/catalyst-kit", Digest: kitDigest}) {
		t.Errorf("%d pins; header %+v", pins, r)
	}
	if !strings.Contains(" "+kitFiles2+" ", " clusters/_template/bootstrap-kit/sovereign-release.yaml ") || !strings.Contains(" "+kitFiles2, " clusters/_template/sovereign-object/job.yaml") || packFiles != "pack.yaml tofu-providers.txt" {
		t.Errorf("the kit artifact holds %s; the provider pack %s", kitFiles2, packFiles)
	}
	cm := readFile(filepath.Join(out, "kit", "clusters", "_template", "bootstrap-kit", "sovereign-release.yaml"))
	k := readFile(filepath.Join(out, "kit", "clusters", "_template", "bootstrap-kit", "kustomization.yaml"))
	if !strings.Contains(string(cm), "  RELEASE_RUNNING_VERSION: \"1.4.0\"\n  GITOPS_REVISION: \"v1.4.0\"\n  REGISTRY_PATH_TOFU_PROVIDERS: \"openova-io/tofu-providers-2\"\n") || !strings.Contains(string(cm), "commit "+sha) ||
		!strings.Contains(string(k), "- 03-sovereign-object.yaml\n- sovereign-release.yaml\n") {
		t.Errorf("sovereign-release.yaml:\n%s\nkustomization.yaml:\n%s", cm, k)
	}
	if evidence[0] != "commit "+sha || !strings.Contains(evidence[2], "19 artifacts: 3 chart, 7 image, 1 xpkg, 1 tofu-provider, 1 provider-pack, 6 node-artifact") {
		t.Errorf("evidence %q", evidence)
	}
}

// TestBuildIsDeterministic: two builds of one commit write the same bytes,
// file for file.
func TestBuildIsDeterministic(t *testing.T) {
	repo, sha := fixtureRepo(t)
	trees := []map[string]string{}
	for i := 0; i < 2; i++ {
		out := filepath.Join(t.TempDir(), "out")
		if _, err := runBuild(t, repo, sha, out, testDeps(registry(), filepath.Join(fixture, "charts"))); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		_ = filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				b := readFile(p)
				info, _ := d.Info()
				rel, _ := filepath.Rel(out, p)
				files[rel] = info.Mode().String() + " " + string(b)
			}
			return err
		})
		trees = append(trees, files)
	}
	for name := range trees[0] {
		if trees[0][name] != trees[1][name] {
			t.Errorf("%s differs between the two builds", name)
		}
	}
	if len(trees[0]) < 10 || len(trees[0]) != len(trees[1]) {
		t.Errorf("the builds wrote %d and %d files", len(trees[0]), len(trees[1]))
	}
}

// TestBuildFailsOnUnresolvedImage: a reference the registry cannot resolve
// fails the build, every such reference is named with where it was read,
// and no release.yaml is written.
func TestBuildFailsOnUnresolvedImage(t *testing.T) {
	repo, sha := fixtureRepo(t)
	reg := registry()
	delete(reg, "quay.io/fixture/standby:4.5")
	delete(reg, "ghcr.io/fixture/gamma:0.3.0")
	out := filepath.Join(t.TempDir(), "out")
	_, err := runBuild(t, repo, sha, out, testDeps(reg, filepath.Join(fixture, "charts")))
	want := "2 references cannot be resolved to a digest:\n" +
		"  clusters/_template/bootstrap-kit/01-bp-alpha.yaml (HelmRelease bp-alpha) rendered with value set 2: quay.io/fixture/standby:4.5: the registry answered 404 Not Found\n" +
		"  platform/gamma/blueprint.yaml rendered with its defaults: ghcr.io/fixture/gamma:0.3.0: the registry answered 404 Not Found"
	if err == nil || err.Error() != want {
		t.Fatalf("error:\n%v\nwant:\n%s", err, want)
	}
	if _, serr := os.Stat(filepath.Join(out, "release.yaml")); serr == nil {
		t.Error("a failed build wrote release.yaml")
	}
}

// TestBuildAddsAnnotatedImages: an image that a chart names only in its
// Chart.yaml annotation artifacthub.io/images is listed; without the
// annotation it is not.
func TestBuildAddsAnnotatedImages(t *testing.T) {
	repo, sha := fixtureRepo(t)
	charts := filepath.Join(t.TempDir(), "charts")
	if err := copyTree(filepath.Join(fixture, "charts"), charts, ""); err != nil {
		t.Fatal(err)
	}
	listed := func() bool {
		out := filepath.Join(t.TempDir(), "out")
		if _, err := runBuild(t, repo, sha, out, testDeps(registry(), charts)); err != nil {
			t.Fatal(err)
		}
		for _, a := range readRelease(t, out).Artifacts {
			if a.Path == "openova-io/openova/beta-worker" && a.Kind == release.KindImage && a.Digest == dg("3") {
				return true
			}
		}
		return false
	}
	if !listed() {
		t.Fatal("the annotated image is not listed")
	}
	if err := os.WriteFile(filepath.Join(charts, "bp-beta-2.0.0", "Chart.yaml"), []byte("apiVersion: v2\nname: bp-beta\nversion: 2.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if listed() {
		t.Error("the image is listed without the annotation that names it")
	}
}

// TestUsageAndReleaseTool: a call without --commit or --version, or with an
// argument left over, is refused, and so is the --base of the pull request's
// check: the release build takes no image that is not built yet;
// scripts/release-tool release-build <args>
// and scripts/release-tool build <args> run sovereign-ops release-build
// <args>, the arguments unchanged.
func TestUsageAndReleaseTool(t *testing.T) {
	for _, args := range [][]string{{"--version", "1.0.0"}, {"--commit", "abc"}, {"--commit", "abc", "--version", "1.0.0", "extra"},
		{"--commit", "abc", "--version", "1.0.0", "--base", "HEAD^1"}, {"--commit", "abc", "--version", "1.0.0", "--builds", "x"}} {
		if _, err := mainWith(context.Background(), args, io.Discard, deps{}); err == nil || err.Error() != usage {
			t.Errorf("%v: %v", args, err)
		}
	}
	bin := t.TempDir()
	standIn := []byte("#!/bin/sh\nprintf '%s|' \"$@\"\n")
	if err := os.WriteFile(filepath.Join(bin, "sovereign-ops"), standIn, 0o600); err != nil {
		t.Fatal(err)
	}
	err := os.Chmod(filepath.Join(bin, "sovereign-ops"), 0o700) // #nosec G302 -- the stand-in program must be executable
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"release-build", "build"} {
		cmd := exec.Command("sh", "../../../../../scripts/release-tool", word, "--commit", "abc", "--version", "1.0.0", "--out", "a b") // #nosec G204 -- word is one of the two literal words of this loop
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		if out, err := cmd.Output(); err != nil || string(out) != "release-build|--commit|abc|--version|1.0.0|--out|a b|" {
			t.Errorf("release-tool %s ran %q, %v", word, out, err)
		}
	}
}

// repoOf commits the folder dir as a new git repository and returns the commit.
func repoOf(t *testing.T, dir string) string {
	t.Helper()
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"commit", "-q", "-m", "fixture"}, {"rev-parse", "HEAD"}} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- git with the arguments of the test
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE=2026-11-30T12:00:00Z", "GIT_COMMITTER_DATE=2026-11-30T12:00:00Z",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		if args[0] == "rev-parse" {
			return strings.TrimSpace(string(out))
		}
	}
	return ""
}

// SOV-510: --kit-only writes the kit artifact of the release and nothing else:
// no release.yaml, no provider pack, and it asks no registry and renders no
// chart. Its kit is the one artifact the full build of the commit writes.
func TestKitOnlyBuildIsTheKitOfTheRelease(t *testing.T) {
	repo, sha := fixtureRepo(t)
	full := filepath.Join(t.TempDir(), "full")
	if _, err := runBuild(t, repo, sha, full, testDeps(registry(), filepath.Join(fixture, "charts"))); err != nil {
		t.Fatal(err)
	}
	fullKit, _ := artifact(t, full, "openova-io/release/catalyst-kit:1.4.0")
	only := filepath.Join(t.TempDir(), "only")
	none := deps{resolve: func(context.Context, ref) (string, error) {
		t.Error("--kit-only asked a registry")
		return "", errors.New("no")
	},
		fetch: func(context.Context, ref, string) (string, error) {
			t.Error("--kit-only fetched a chart")
			return "", errors.New("no")
		},
		render: func(context.Context, string, string, string, string, string) ([]byte, error) {
			t.Error("--kit-only rendered")
			return nil, errors.New("no")
		},
		download: func(context.Context, string) ([]byte, error) {
			t.Error("--kit-only downloaded a file")
			return nil, errors.New("no")
		}}
	evidence, err := mainWith(context.Background(), []string{"--repo", repo, "--commit", sha, "--version", "1.4.0", "--out", only, "--kit-only"}, io.Discard, none)
	if err != nil {
		t.Fatal(err)
	}
	kit, files := artifact(t, only, "openova-io/release/catalyst-kit:1.4.0")
	var idx struct{ Manifests []descriptor }
	_ = json.Unmarshal(readFile(filepath.Join(only, "oci", "index.json")), &idx)
	if _, err := os.Stat(filepath.Join(only, "release.yaml")); !os.IsNotExist(err) || len(idx.Manifests) != 1 || kit != fullKit ||
		!strings.Contains(" "+files+" ", " clusters/_template/bootstrap-kit/sovereign-release.yaml ") || evidence[3] != "written to "+only {
		t.Errorf("--kit-only: release.yaml %v, %d manifests, kit %s (the full build's %s), files %s, evidence %q", err, len(idx.Manifests), kit, fullKit, files, evidence)
	}
}

// SOV-510: the kit artifact holds every file outside the kit that a
// kustomization.yaml of the kit names, at its path in the tree, so a Flux
// Kustomization that applies that folder from the artifact finds it; an entry
// that leaves the tree, a remote entry and an entry the commit does not hold
// are refused, each named.
func TestKitArtifactHoldsTheFilesTheKitNamesOutsideIt(t *testing.T) {
	for _, tc := range []struct {
		name, entry, refused string
	}{
		{"a file and a folder outside the kit", "", ""},
		{"an entry that leaves the tree", "../../../../outside.yaml", "outside the tree"},
		{"a remote entry", "https://example.invalid/x.yaml", "names the remote https://example.invalid/x.yaml"},
		{"an entry the commit does not hold", "../../../products/x/gone.yaml", "the kit names"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "src")
			if err := copyTree(fixture, dir, "charts"); err != nil {
				t.Fatal(err)
			}
			write := func(p, body string) {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, p), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			entries := "  - ../../../products/x/crds/a.yaml\n  - ../../../products/x/dir\n  - b.yaml\n"
			if tc.entry != "" {
				entries += "  - " + tc.entry + "\n"
			}
			write("clusters/_template/extra/kustomization.yaml", "resources:\n"+entries)
			write("clusters/_template/extra/b.yaml", "kind: B\n")
			write("products/x/crds/a.yaml", "kind: A\n")
			write("products/x/dir/c.yaml", "kind: C\n")
			write("products/x/other.yaml", "kind: Other\n")
			sha := repoOf(t, dir)
			out := filepath.Join(t.TempDir(), "out")
			_, err := mainWith(context.Background(), []string{"--repo", dir, "--commit", sha, "--version", "1.4.0", "--out", out, "--kit-only"}, io.Discard, deps{})
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("got %v, want a refusal that says %q", err, tc.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, files := artifact(t, out, "openova-io/release/catalyst-kit:1.4.0")
			f := " " + files + " "
			if !strings.Contains(f, " products/x/crds/a.yaml ") || !strings.Contains(f, " products/x/dir/c.yaml ") || strings.Contains(f, "products/x/other.yaml") ||
				!strings.Contains(f, " clusters/_template/extra/b.yaml ") {
				t.Errorf("the kit artifact holds %s", files)
			}
		})
	}
}
