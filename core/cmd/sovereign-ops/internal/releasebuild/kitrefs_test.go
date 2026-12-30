package releasebuild

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixtureTree copies the fixture without charts/ into a folder: no git, no registry.
func fixtureTree(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "src")
	if err := copyTree(fixture, dir, "charts"); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The fixture's Job of sovereign-object names sovereign-ops with no tag; the images entry of
// the Flux Kustomization of slot 03 gives it one, so the kit passes.
func TestKitRefsPassesWhenAnOverrideTagsAPlainImage(t *testing.T) {
	ev, err := KitRefs(context.Background(), []string{"--tree", fixtureTree(t)}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ev, "\n") == "" || !strings.Contains(ev[1], "each with a tag or a digest") {
		t.Fatalf("evidence: %q", ev)
	}
}

// Without the slot that holds the images entry (the hand-over scenario's prune removed slot
// 12b of the real kit and kept its folder), the Job's image has neither tag nor digest: named
// with its file and object, as release-build names the reference it then cannot resolve.
func TestKitRefsNamesAPlainImageWhoseOverrideIsGone(t *testing.T) {
	dir := fixtureTree(t)
	if err := os.Remove(filepath.Join(dir, "clusters/_template/bootstrap-kit/03-sovereign-object.yaml")); err != nil {
		t.Fatal(err)
	}
	_, err := KitRefs(context.Background(), []string{"--tree", dir}, &bytes.Buffer{})
	want := "clusters/_template/sovereign-object/job.yaml (Job "
	if err == nil || !strings.Contains(err.Error(), want) ||
		!strings.Contains(err.Error(), "ghcr.io/openova-io/openova/sovereign-ops has neither tag nor digest") {
		t.Fatalf("err %v, want one naming %s and the image sovereign-ops", err, want)
	}
	// The busybox of the same Job has its tag: not named.
	if strings.Contains(err.Error(), "busybox") {
		t.Fatalf("a reference with a tag is named: %v", err)
	}
}

// What release-build refuses before it asks a registry is named too: a chart source that is
// not an OCI HelmRepository, and a reference it cannot read.
func TestKitRefsNamesTheKitProblems(t *testing.T) {
	dir := fixtureTree(t)
	extra := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: from-git\n  namespace: flux-system\n" +
		"spec:\n  chart:\n    spec:\n      chart: ./chart\n      sourceRef:\n        kind: GitRepository\n        name: openova\n" +
		"---\napiVersion: v1\nkind: Pod\nmetadata:\n  name: p\nspec:\n  containers:\n    - name: c\n      image: Not/A:Reference\n"
	if err := os.WriteFile(filepath.Join(dir, "clusters/_template/bootstrap-kit/04-extra.yaml"), []byte(extra), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := KitRefs(context.Background(), []string{"--tree", dir}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "(HelmRelease from-git): its chart source GitRepository:flux-system/openova is not an OCI HelmRepository") ||
		!strings.Contains(err.Error(), "(Pod p): \"Not/A:Reference\" is not a reference to a registry artifact") {
		t.Fatalf("err %v", err)
	}
}

func TestKitRefsUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"--tree"}, {"--tree", "x", "extra"}} {
		if _, err := KitRefs(context.Background(), args, &bytes.Buffer{}); err == nil || err.Error() != refsUsage {
			t.Errorf("%q: err %v, want the usage", args, err)
		}
	}
	if _, err := KitRefs(context.Background(), []string{"--tree", t.TempDir()}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "the value set") {
		t.Errorf("a folder without the value sets: err %v", err)
	}
}

func TestPinned(t *testing.T) {
	for s, want := range map[string]bool{"a/b": false, "a/b:1": true, "a/b@sha256:" + strings.Repeat("0", 64): true,
		"localhost:5000/b": false, "localhost:5000/b:2": true, "busybox": false} {
		if pinned(s) != want {
			t.Errorf("pinned(%q) = %v, want %v", s, !want, want)
		}
	}
}
