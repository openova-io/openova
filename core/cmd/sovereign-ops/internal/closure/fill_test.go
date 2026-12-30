package closure

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// realFillBound is the bound the program runs with; the tests wait milliseconds.
var realFillBound = fillBound

func init() {
	fillPause, fillPauseMax, fillBound = 4*time.Millisecond, 20*time.Millisecond, 10*time.Second
	retryPause, retryPauseMax, restDefault = 2*time.Millisecond, 8*time.Millisecond, 20*time.Millisecond
	retryBound = 10 * time.Second
}

// boundPauses bounds a copy of this test to n pauses, however long the machine
// takes for the rest of it: the clock of the bound moves one retryPauseMax at
// each reading, which is the start of the copy and each pause. An artifact that
// fails alone, with no rest longer than a pause, is tried n times; artifacts
// that fail side by side share the n. A bound in wall time is not used here: on
// a loaded machine the artifacts before the one that fails took all of it, and
// the one that fails was tried once.
func boundPauses(t *testing.T, n int) {
	t.Helper()
	wasBound, wasClock := retryBound, boundClock
	var reads atomic.Int64
	start := time.Now()
	retryBound = time.Duration(n) * retryPauseMax
	boundClock = func() time.Time { return start.Add(time.Duration(reads.Add(1)-1) * retryPauseMax) }
	t.Cleanup(func() { retryBound, boundClock = wasBound, wasClock })
}

// filling makes f a mirror that fills itself: a GET of a blob answers 404 n
// times and then the blob. The counts it returns are per "<repo>@<digest>".
func (f *fake) filling(n int) map[string]int {
	asked := map[string]int{}
	f.locked(func() {
		f.missing = func(repo, ref string) bool {
			if _, blob := f.blobs[repo][ref]; !blob {
				return false
			}
			asked[repo+"@"+ref]++
			return asked[repo+"@"+ref] <= n
		}
	})
	return asked
}

// The candidate is read at a mirror that serves no file at the first asks. One
// run waits for the bill and for every pack, and pushes them all.
func TestPackPushWaitsForAMirrorThatFills(t *testing.T) {
	x, g := newFixture(t), pushGitea(t)
	other := candPath + "/provider-packs/other"
	d := x.origin.artifact(other, tgz(t, map[string]string{"pack.yaml": "name: other\n"}))
	x.arts = append(x.arts, release.Artifact{Path: strings.TrimSuffix(packRep, "local") + "other", Digest: d, Kind: release.KindProviderPack})
	x.stage(t, candVersion, x.key)
	asked := x.origin.filling(3)
	ev, err := newPushRun(t, x, g.srv.URL).ofCandidate(x).run()
	if err != nil {
		t.Fatal(err)
	}
	if len(ev) != 1 || !strings.Contains(ev[0], x.pack) || !strings.Contains(ev[0], d) {
		t.Fatalf("evidence %q", ev)
	}
	bare := filepath.Join(g.root, "openova", "provider-pack")
	if got := gitOut(t, bare, "show", "v"+candVersion+":infra/providers/other/pack.yaml"); got != "name: other" {
		t.Fatalf("the second pack holds %q", got)
	}
	packs := 0
	x.origin.locked(func() {
		for what, n := range asked {
			if n != 4 {
				t.Errorf("%s was asked %d times, want 4", what, n)
			}
			if strings.Contains(what, "/provider-packs/") {
				packs++
			}
		}
	})
	if packs != 2 {
		t.Errorf("the files of %d packs were waited for, want 2: %v", packs, asked)
	}
}

// Every pack's file is asked for before any is served: the mirror here serves
// none until it was asked for both, so a run that waits for the first before it
// asks for the second never ends well.
func TestPackPushAsksForAllPacksBeforeItWaits(t *testing.T) {
	x, g := newFixture(t), pushGitea(t)
	other := candPath + "/provider-packs/other"
	d := x.origin.artifact(other, tgz(t, map[string]string{"pack.yaml": "name: other\n"}))
	x.arts = append(x.arts, release.Artifact{Path: strings.TrimSuffix(packRep, "local") + "other", Digest: d, Kind: release.KindProviderPack})
	x.stage(t, candVersion, x.key)
	shortBound(t)
	seen := map[string]bool{}
	x.origin.locked(func() {
		x.origin.missing = func(repo, ref string) bool {
			if _, blob := x.origin.blobs[repo][ref]; !blob || !strings.Contains(repo, "/provider-packs/") {
				return false
			}
			seen[repo] = true
			return len(seen) < 2
		}
	})
	if _, err := newPushRun(t, x, g.srv.URL).ofCandidate(x).run(); err != nil {
		t.Fatal(err)
	}
}

func shortBound(t *testing.T) {
	t.Helper()
	was := fillBound
	fillBound = 500 * time.Millisecond
	t.Cleanup(func() { fillBound = was })
}

// A file that never comes ends the run as a final failure after the bound, and
// the error says what was asked for, where and how often. Nothing is pushed.
func TestPackPushGivesUpAfterTheBound(t *testing.T) {
	x, g := newFixture(t), pushGitea(t)
	x.stage(t, candVersion, x.key)
	shortBound(t)
	x.origin.locked(func() {
		x.origin.missing = func(repo, ref string) bool {
			_, blob := x.origin.blobs[repo][ref]
			return blob && strings.HasSuffix(repo, "/provider-packs/local")
		}
	})
	_, err := newPushRun(t, x, g.srv.URL).ofCandidate(x).run()
	if err == nil || errors.Is(err, ops.ErrTransient) ||
		!strings.Contains(err.Error(), "GET "+x.origin.host()+"/"+candPath+"/provider-packs/local@sha256:") ||
		!strings.Contains(err.Error(), ": file not found, asked ") {
		t.Fatalf("error %v", err)
	}
	if got := gitOut(t, filepath.Join(g.root, "openova", "provider-pack"), "tag", "--list"); got != "" {
		t.Fatalf("a failed run pushed %q", got)
	}
}

// Only a digest on a mirror is asked again: a tag is asked once there, and a
// digest once on a registry that is no mirror. A cancelled run stops waiting.
func TestOnlyADigestOnAMirrorIsAskedAgain(t *testing.T) {
	f, d := newFake(t), digest([]byte("absent"))
	r := f.client("")
	once := func(what, prefix, want string, err error) {
		t.Helper()
		if n := f.tries("GET " + prefix); !errors.Is(err, errNotFound) || !strings.HasSuffix(err.Error(), want) || n != 1 {
			t.Errorf("%s: error %v after %d asks, want one ask and %q", what, err, n, want)
		}
	}
	_, err := r.blobBytes(t.Context(), "a/b", d)
	once("a file on no mirror", "/v2/a/b/blobs/", "@"+d+": file not found", err)
	r.fill = io.Discard
	_, _, _, err = r.manifest(t.Context(), "a/b", "1.0.0")
	once("a tag on a mirror", "/v2/a/b/manifests/", ":1.0.0: manifest not found", err)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, _, _, err := r.manifest(ctx, "a/c", d); !errors.Is(err, context.DeadlineExceeded) || f.tries("GET /v2/a/c/manifests/") < 2 {
		t.Errorf("a cancelled wait: error %v", err)
	}
}

// The cutover's copy reads the same bill at the same mirror: its first read and
// its copy both wait for the files there.
func TestCopiesACandidateFromAMirrorThatFills(t *testing.T) {
	x := newFixture(t)
	p, kit := x.parentOf(t, "https", version)
	args := x.proxyArgs(t, p, kit)
	asked := p.filling(3)
	if rel, err := ReadRelease(context.Background(), args, io.Discard); err != nil || rel.Version != version {
		t.Fatalf("the read of the release: %v, %v", rel, err)
	}
	if ev, err := Main(context.Background(), args, io.Discard); err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
	if !has(x.dest.state(), "tag "+packRep+":"+version+" "+x.pack) || len(asked) == 0 {
		t.Errorf("the pack was not copied; asked %v", asked)
	}
}
