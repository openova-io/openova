package closure

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// candidateArgs are the flags of a copy with the settings of a Sovereign that
// runs the release v: release is its RELEASE_VERSION, kit its CATALOG_URL.
func (x *fixture) candidateArgs(t *testing.T, v, release, kit string) []string {
	t.Helper()
	ca := filepath.Join(t.TempDir(), "both.pem")
	a, err := os.ReadFile(x.origin.ca)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(x.dest.ca)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ca, append(a, b...), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELEASE_PUBLIC_KEY_B64", x.keyB64)
	return []string{"--version", v, "--from", x.origin.host(), "--to", x.dest.host(), "--release-path", relPath,
		"--from-ca", ca, "--to-ca", ca, "--candidate", release, "--candidate-kit", kit}
}

func (x *fixture) candidateKitURL() string {
	return "https://" + x.origin.host() + "/" + candPath + "/catalyst-kit"
}

// dropReleased removes from the origin what a release has only after its
// promotion: the bill, the kit and the packs at their release paths. The other
// artifacts are there from the cut on.
func (x *fixture) dropReleased() {
	x.origin.mu.Lock()
	defer x.origin.mu.Unlock()
	for _, r := range []string{bomRepo, kitRepo, packRep} {
		delete(x.origin.manifests, r)
		delete(x.origin.tags, r)
		delete(x.origin.blobs, r)
	}
}

// A Sovereign made from a candidate gets the release it runs before the
// promotion, and its registry then holds what it would hold after a copy of the
// promoted release: the release paths with the version tag, no candidate path
// and no id. The origin keeps its state.
func TestCopiesTheCandidateTheSovereignRuns(t *testing.T) {
	x := newFixture(t)
	x.stage(t, version, x.key)
	x.dropReleased()
	before := x.origin.state()
	args := x.candidateArgs(t, version, candID, x.candidateKitURL())
	ev, err := Main(context.Background(), args, io.Discard)
	if err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
	if !strings.Contains(ev[0], candPath+"/catalyst-bom@") || !strings.Contains(ev[0], candPath+"/catalyst-kit@") {
		t.Errorf("the evidence does not name where the candidate was read: %q", ev[0])
	}
	got := x.dest.state()
	for _, s := range got {
		if strings.Contains(s, candPath) || strings.Contains(s, candID) {
			t.Errorf("the Sovereign's registry holds a name of the candidate: %s", s)
		}
	}
	for _, s := range []string{"tag " + bomRepo + ":" + version + " ", "tag " + kitRepo + ":" + version + " " + x.kit,
		"tag " + packRep + ":" + version + " " + x.pack, "tag " + chartRep + ":1.4.2 " + x.chart, "tag " + imgRepo + ":1.16.0 " + x.img} {
		if !has(got, s) {
			t.Errorf("the Sovereign's registry does not hold %q", s)
		}
	}
	if got := x.origin.state(); !reflect.DeepEqual(got, before) {
		t.Fatalf("the copy changed the origin:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
	}
	// What step 08 and every reader after the cutover asks: the running version on --to.
	verify := []string{"--version", version, "--verify-only", "--to", x.dest.host(), "--release-path", relPath, "--to-ca", args[11]}
	if ev, err := Main(context.Background(), verify, io.Discard); err != nil {
		t.Fatalf("the copied release does not verify on the Sovereign's registry: %q, %v", ev, err)
	}
	// Again: everything is present.
	if ev, err := Main(context.Background(), args, io.Discard); err != nil || !has(ev, " 0 artifacts copied") {
		t.Fatalf("a second copy: %q, %v", ev, err)
	}
}

// The promotion of the candidate changes nothing for a Sovereign that copied it
// before: the same digests are at the same tags.
func TestTheCopyOfACandidateIsTheReleasesCopy(t *testing.T) {
	x := newFixture(t)
	x.stage(t, version, x.key)
	if ev, err := Main(context.Background(), x.candidateArgs(t, version, candID, x.candidateKitURL()), io.Discard); err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
	if ev, err := Main(context.Background(), x.candidateArgs(t, version, version, ""), io.Discard); err != nil || !has(ev, " 0 artifacts copied") {
		t.Fatalf("%q, %v", ev, err)
	}
	digests := func(state []string) []string {
		var out []string
		for _, s := range state {
			if strings.HasPrefix(s, "tag ") && !strings.Contains(s, ".sig") {
				out = append(out, s)
			}
		}
		sort.Strings(out)
		return out
	}
	if got, want := digests(x.dest.state()), digests(x.want); !reflect.DeepEqual(got, want) {
		t.Fatalf("the Sovereign's registry has the tags\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A promoted release is read at the release paths whatever else is set: a
// version as RELEASE_VERSION, none, and the address of a kit that was left over.
func TestCopiesAPromotedRelease(t *testing.T) {
	for name, c := range map[string]struct {
		release string
		kit     bool
	}{
		"a version":                    {version, false},
		"a version and an old address": {version, true},
		"nothing":                      {"", false},
		"only an old address":          {"", true},
	} {
		t.Run(name, func(t *testing.T) {
			x := newFixture(t)
			kit := ""
			if c.kit {
				kit = x.candidateKitURL()
			}
			if ev, err := Main(context.Background(), x.candidateArgs(t, version, c.release, kit), io.Discard); err != nil {
				t.Fatalf("%q, %v", ev, err)
			}
			if got := x.dest.state(); !reflect.DeepEqual(got, x.want) {
				t.Fatalf("the Sovereign's registry holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(x.want, "\n"))
			}
		})
	}
}

// A candidate that cannot be found, is of another version, is not signed with
// the release key or is named with half its settings is refused with the reason,
// at once, and nothing is written.
func TestRefusesACandidate(t *testing.T) {
	kitAt := func(host string) string { return "https://" + host + "/" + candPath + "/catalyst-kit" }
	for name, c := range map[string]struct {
		staged, version, id string
		kit                 func(origin string) string
		foreign             bool
		want                string
	}{
		"not staged":             {staged: version, version: version, id: "20260102T030405Z-fffffff", want: candPath + "/catalyst-bom:20260102T030405Z-fffffff does not exist"},
		"of another version":     {staged: "1.2.4", version: version, id: candID, want: "holds the release 1.2.4, not " + version},
		"of another key":         {staged: version, version: version, id: candID, foreign: true, want: candPath + "/catalyst-bom"},
		"without a version":      {staged: version, id: candID, want: "--version is empty"},
		"without its kit":        {staged: version, version: version, id: candID, kit: func(string) string { return "" }, want: "--candidate-kit is empty"},
		"with no address":        {staged: version, version: version, id: candID, kit: func(h string) string { return "https://" + h + "/" }, want: "--candidate-kit is"},
		"on another registry":    {staged: version, version: version, id: candID, kit: func(string) string { return kitAt("registry.example.org") }, want: "not on the origin"},
		"over another transport": {staged: version, version: version, id: candID, kit: func(h string) string { return "http" + strings.TrimPrefix(kitAt(h), "https") }, want: "not on the origin"},
	} {
		t.Run(name, func(t *testing.T) {
			x := newFixture(t)
			key := x.key
			if c.foreign {
				key, _ = newKey(t)
			}
			x.stage(t, c.staged, key)
			kit := x.candidateKitURL()
			if c.kit != nil {
				kit = c.kit(x.origin.host())
			}
			args := append(x.candidateArgs(t, c.version, c.id, kit), "--channel", "stable")
			ev, err := Main(context.Background(), args, io.Discard)
			if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, ops.ErrTransient) {
				t.Fatalf("evidence %q, error %v; want %q", ev, err, c.want)
			}
			if got := x.dest.state(); len(got) != 0 {
				t.Fatalf("a refused copy wrote %q", got)
			}
		})
	}
}

// --verify-only reads --to, which never holds a candidate path.
func TestVerifyOnlyTakesNoCandidate(t *testing.T) {
	base := []string{"--version", version, "--to", "registry.alpha.example.org", "--release-path", relPath, "--verify-only"}
	for _, f := range []string{"--candidate", "--candidate-kit"} {
		if _, err := parse(append(slices.Clone(base), f, "x"), io.Discard); err == nil || err.Error() != usage {
			t.Errorf("%s: %v, want the usage", f, err)
		}
	}
}
