package flip

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"sigs.k8s.io/yaml"
)

// withoutMarks is the object without the annotations a step writes.
func withoutMarks(o map[string]interface{}) map[string]interface{} {
	meta, _ := o["metadata"].(map[string]interface{})
	if a, ok := meta["annotations"].(map[string]interface{}); ok {
		delete(a, changeIDKey)
		delete(a, beforeKey)
		if len(a) == 0 {
			delete(meta, "annotations")
		}
	}
	return o
}

func files(t *testing.T, w gitwrite.Writer) []map[string]interface{} {
	t.Helper()
	return []map[string]interface{}{withoutMarks(readDoc(t, w, "region-a")), withoutMarks(readDoc(t, w, "region-b")),
		withoutMarks(readCatalog(t, w, "region-a")), withoutMarks(readCatalog(t, w, "region-b"))}
}

// TestBackRestoresEveryRegionAndASecondFlipFollows: one commit brings every
// file of both regions to what it said before the flip, a candidate's tag and
// plain http among it; a second way back commits nothing; the second flip
// gives what the first gave.
func TestBackRestoresEveryRegionAndASecondFlipFollows(t *testing.T) {
	w := seeded(t)
	defer w.Close()
	w.Put(repo, catPath("region-b"), catalogDoc("http", "20260101T000000Z-abcdef0"))
	ctx := context.Background()
	before := files(t, w)
	if _, _, err := Flip(ctx, w, repo, fqdn, release); err != nil {
		t.Fatal(err)
	}
	flipped := files(t, w)
	if reflect.DeepEqual(before, flipped) {
		t.Fatal("the flip changed nothing")
	}
	// A second run of the flip must not overwrite the record.
	if _, _, err := Flip(ctx, w, repo, fqdn, release); err != nil {
		t.Fatal(err)
	}
	_, p, err := Back(ctx, w, repo, fqdn)
	if err != nil || len(w.Commits()) != 2 {
		t.Fatalf("err %v, %d commits, want the flip and one way back", err, len(w.Commits()))
	}
	if got := files(t, w); !reflect.DeepEqual(got, before) {
		t.Fatalf("after the way back\n%v\nwant\n%v", got, before)
	}
	if strings.Join(p.Origins, ",") != "harbor.parent.invalid" || len(p.Locals) != 2 {
		t.Fatalf("plan %+v", p)
	}
	if _, _, err := Back(ctx, w, repo, fqdn); err != nil || len(w.Commits()) != 2 {
		t.Fatalf("a second way back: err %v, %d commits", err, len(w.Commits()))
	}
	if _, _, err := Flip(ctx, w, repo, fqdn, release); err != nil {
		t.Fatal(err)
	}
	if got := files(t, w); !reflect.DeepEqual(got, flipped) {
		t.Fatalf("after the second flip\n%v\nwant\n%v", got, flipped)
	}
}

// TestBackRefusesWithoutACommit: one file of one region that cannot go back
// leaves every region as it is.
func TestBackRefusesWithoutACommit(t *testing.T) {
	edit := func(t *testing.T, w *fake.Writer, path string, f func(map[string]interface{})) {
		t.Helper()
		b, _, err := w.Read(context.Background(), gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{"region-b"}), repo, path)
		if err != nil {
			t.Fatal(err)
		}
		var o map[string]interface{}
		if err := yaml.Unmarshal(b, &o); err != nil {
			t.Fatal(err)
		}
		f(o)
		if b, err = yaml.Marshal(o); err != nil {
			t.Fatal(err)
		}
		w.Put(repo, path, b)
	}
	noRecord := func(o map[string]interface{}) {
		delete(o["metadata"].(map[string]interface{})["annotations"].(map[string]interface{}), beforeKey)
	}
	for name, c := range map[string]struct {
		change func(*testing.T, *fake.Writer)
		want   string
	}{
		"document without a record": {func(t *testing.T, w *fake.Writer) {
			edit(t, w, docPath("region-b"), noRecord)
		}, "before the flip kept a record"},
		"catalog without a record": {func(t *testing.T, w *fake.Writer) {
			edit(t, w, catPath("region-b"), noRecord)
		}, "before the flip kept a record"},
		"a release that moved": {func(t *testing.T, w *fake.Writer) {
			edit(t, w, catPath("region-b"), func(o map[string]interface{}) {
				o["spec"].(map[string]interface{})["ref"].(map[string]interface{})["tag"] = "2.4.0"
			})
		}, "the release moved since"},
	} {
		t.Run(name, func(t *testing.T) {
			w := seeded(t)
			defer w.Close()
			if _, _, err := Flip(context.Background(), w, repo, fqdn, release); err != nil {
				t.Fatal(err)
			}
			c.change(t, w)
			commits := len(w.Commits())
			_, _, err := Back(context.Background(), w, repo, fqdn)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "region-b") {
				t.Fatalf("err %v, want %q of region-b", err, c.want)
			}
			if len(w.Commits()) != commits {
				t.Fatal("a refused way back committed")
			}
		})
	}
}

// atOrigin is a cluster whose kit consumes the origin again, next to an
// Organization's own source at the region's registry.
func atOrigin() *fakeCluster {
	c := chartRegion(handled("True", "pulled"))
	c.objects["ocirepositories"] = []map[string]interface{}{obj("flux-system", "catalog",
		map[string]interface{}{"url": "oci://harbor.parent.invalid/release/catalyst-kit"}, 1, 1, "Ready", "True")}
	c.objects["helmrepositories"] = []map[string]interface{}{
		obj("flux-system", "bp-parent", map[string]interface{}{"type": "oci", "url": "oci://harbor.parent.invalid/openova-io"}, 1, 1),
		obj("org-one", "own", map[string]interface{}{"url": "https://harbor.a." + fqdn + "/chartrepo/own"}, 1, 1, "Ready", "False")}
	return c
}

// TestRunBackNeedsEveryRegionAndWaitsForEvery: a region Git names and no
// cluster answers for refuses the step before the commit; with both, the step
// waits for the sources of the kit in each.
func TestRunBackNeedsEveryRegionAndWaitsForEvery(t *testing.T) {
	w := seeded(t)
	defer w.Close()
	ctx := context.Background()
	if _, _, err := Flip(ctx, w, repo, fqdn, release); err != nil {
		t.Fatal(err)
	}
	wait := func(targets ...Target) ([]string, error) {
		return runBack(ctx, w, repo, fqdn, targets, time.Now().Add(100*time.Millisecond), time.Millisecond)
	}
	if _, err := wait(Target{"primary", atOrigin()}); err == nil || !strings.Contains(err.Error(), "names 2 regions") || len(w.Commits()) != 1 {
		t.Fatalf("one readable region of two: err %v, %d commits", err, len(w.Commits()))
	}
	stale := atOrigin()
	stale.objects["ocirepositories"] = healthy()["ocirepositories"]
	if _, err := wait(Target{"primary", atOrigin()}, Target{"region-b", stale}); err == nil || !strings.Contains(err.Error(), "region-b OCIRepository flux-system/catalog") {
		t.Fatalf("a region still at its own registry: err %v", err)
	}
	evidence, err := wait(Target{"primary", atOrigin()}, Target{"region-b", atOrigin()})
	if err != nil || !strings.Contains(strings.Join(evidence, "\n"), "region region-b: 1 chart(s)") {
		t.Fatalf("err %v, evidence %q", err, evidence)
	}
	if len(w.Commits()) != 2 {
		t.Fatalf("%d commits, want the flip and one way back", len(w.Commits()))
	}
}
