package main

import (
	"strings"
	"testing"
)

// The folder Flux builds before the kit is rendered from this tree with the
// step that brings Flux forward: its account, and its Job with the image the
// Kustomization pins. No name of the seed of first boot is left in it.
func TestRenderFirst(t *testing.T) {
	needTools(t)
	root, err := gitTop(".")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{root: root, self: root, work: t.TempDir(), kyverno: "kyverno"}
	if err := e.setup(); err != nil {
		t.Fatal(err)
	}
	r, err := e.renderFirst()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]obj{}
	for _, o := range r.objects {
		got[str(o["kind"])+"/"+str(dig(o, "metadata", "name"))] = o
	}
	for _, want := range []string{"Secret/object-storage", "Kustomization/flux-first-2-8-0", "ServiceAccount/flux-first", "ClusterRole/flux-first", "Job/flux-first"} {
		if got[want] == nil {
			t.Errorf("%s is not among the %d objects", want, len(r.objects))
		}
	}
	containers, _ := dig(got["Job/flux-first"], "spec", "template", "spec", "containers").([]any)
	if len(containers) != 1 {
		t.Fatalf("the Job has %d containers", len(containers))
	}
	c, _ := containers[0].(obj)
	if image := str(c["image"]); !strings.Contains(image, "/sovereign-ops:") {
		t.Errorf("the image %q is not pinned", image)
	}
	if _, err := e.folder("../outside", nil); err == nil {
		t.Error("a path outside the tree is taken")
	}
	if _, err := e.folder("./", nil); err == nil {
		t.Error("the whole tree is taken as a folder")
	}
}
