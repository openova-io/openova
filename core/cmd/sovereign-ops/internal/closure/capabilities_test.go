package closure

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

const oneRepo, sharedRepo = "proxy-ghcr/example/embeddings", "proxy-ghcr/example/shared"

// capabilityRelease publishes a release with an image of one capability and one
// that two capabilities share.
func capabilityRelease(t *testing.T) (x *fixture, one, shared string) {
	t.Helper()
	x = newFixture(t)
	upstream, _ := newKey(t)
	one, shared = x.origin.image(oneRepo, "embeddings layer"), x.origin.image(sharedRepo, "shared layer")
	x.origin.sign(oneRepo, one, one, upstream)
	x.publish(t, version, append(append([]release.Artifact{}, x.arts...),
		release.Artifact{Path: oneRepo, Digest: one, Kind: release.KindImage, Tags: []string{"1.0"}, Capabilities: []string{"EMBEDDINGS"}},
		release.Artifact{Path: sharedRepo, Digest: shared, Kind: release.KindImage, Capabilities: []string{"EMBEDDINGS", "TRANSCRIPTION"}}))
	return x, one, shared
}

// runWith runs the copy, or with verify the check, as the command does it, with
// the switches state.
func (x *fixture) runWith(t *testing.T, verify bool, state string) (string, error) {
	t.Helper()
	o := x.opts(t)
	var err error
	if o.Capabilities, err = release.ParseCapabilities(state); err != nil {
		t.Fatal(err)
	}
	if verify {
		o.VerifyOnly, o.From = true, nil
	}
	ev, err := Run(context.Background(), o)
	return strings.Join(ev, "\n"), err
}

func (x *fixture) held(repo, d string) (ok bool) {
	x.dest.locked(func() { _, ok = x.dest.manifests[repo][d] })
	return ok
}

// TestLeavesOutOnlyWhatIsKnownToBeOff: which images a copy holds for each state
// of the switches, and that the check of the same state is green.
func TestLeavesOutOnlyWhatIsKnownToBeOff(t *testing.T) {
	for name, c := range map[string]struct {
		state       string
		one, shared bool
	}{
		"off":                        {"EMBEDDINGS=false,TRANSCRIPTION=false", false, false},
		"on":                         {"EMBEDDINGS=true,TRANSCRIPTION=true", true, true},
		"shared by an on and an off": {"EMBEDDINGS=false,TRANSCRIPTION=true", false, true},
		"no switch is named":         {"", true, true},
		"one is not named":           {"EMBEDDINGS=false", false, true},
		"a value nobody knows":       {"EMBEDDINGS=False,TRANSCRIPTION=false", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			x, one, shared := capabilityRelease(t)
			ev, err := x.runWith(t, false, c.state)
			if err != nil || x.held(oneRepo, one) != c.one || x.held(sharedRepo, shared) != c.shared {
				t.Fatalf("%v, embeddings %v, shared %v\n%s", err, x.held(oneRepo, one), x.held(sharedRepo, shared), ev)
			}
			for _, a := range x.arts {
				if !x.held(a.Path, a.Digest) {
					t.Errorf("%s@%s of the base is not copied", a.Path, a.Digest)
				}
			}
			for line, want := range map[string]bool{"left out, EMBEDDINGS is off: " + oneRepo + "@" + one: !c.one,
				"left out, EMBEDDINGS and TRANSCRIPTION is off: " + sharedRepo + "@" + shared: !c.shared} {
				if strings.Contains(ev, line) != want {
					t.Errorf("the evidence says %q: %v, want %v\n%s", line, !want, want, ev)
				}
			}
			if ev, err := x.runWith(t, true, c.state); err != nil {
				t.Fatalf("the check of the same state: %v\n%s", err, ev)
			}
		})
	}
}

// TestFetchesACapabilitySwitchedOnLater: the check of the new state names the
// image that is not here, and the same copy with the switch on brings exactly
// what is missing, with its signature.
func TestFetchesACapabilitySwitchedOnLater(t *testing.T) {
	const on = "EMBEDDINGS=true,TRANSCRIPTION=false"
	x, one, shared := capabilityRelease(t)
	if _, err := x.runWith(t, false, "EMBEDDINGS=false,TRANSCRIPTION=false"); err != nil {
		t.Fatal(err)
	}
	_, err := x.runWith(t, true, on)
	if err == nil || !strings.Contains(err.Error(), oneRepo+"@"+one+" is absent") || !strings.Contains(err.Error(), sharedRepo+"@"+shared+" is absent") {
		t.Fatalf("the check with a capability whose images are not here: %v", err)
	}
	if ev, err := x.runWith(t, false, on); err != nil || !x.held(oneRepo, one) || !x.held(sharedRepo, shared) || !strings.Contains(ev, " 2 artifacts copied by digest,") {
		t.Fatalf("the second copy: %v\n%s", err, ev)
	}
	sig := "sha256-" + strings.TrimPrefix(one, "sha256:") + ".sig"
	if !has(x.dest.state(), "tag "+oneRepo+":"+sig+" ") {
		t.Errorf("the image came without its signature:\n%s", strings.Join(x.dest.state(), "\n"))
	}
	if _, err := x.runWith(t, true, on); err != nil {
		t.Fatal(err)
	}
}

// TestACapabilityAtItsOriginFollowsTheSameRule: an image over the size limit
// lies at its own origin (release.FetchOrigin) and not on --from. Off, it is left
// out; on, it is read there and never asked of the parent.
func TestACapabilityAtItsOriginFollowsTheSameRule(t *testing.T) {
	const repo = "example/large"
	for state, want := range map[string]bool{"EMBEDDINGS=false": false, "EMBEDDINGS=true": true} {
		t.Run(state, func(t *testing.T) {
			w := newWorld(t)
			d := w.vendor.image(repo, "a large layer")
			a := direct(repo, w.vendor.host())
			a.Digest, a.Capabilities = d, []string{"EMBEDDINGS"}
			w.publish(t, version, append(append([]release.Artifact{}, w.arts...), a))
			args := append(append(w.args(t, w.origin), w.flags(t)...), "--capabilities", state)
			ev, err := Main(context.Background(), args, io.Discard)
			if err != nil {
				t.Fatalf("%v\n%s", err, strings.Join(ev, "\n"))
			}
			if w.held(a.Path, d) != want {
				t.Fatalf("held %v, want %v\n%s", !want, want, strings.Join(ev, "\n"))
			}
			if asked, _ := w.origin.log(); has(asked, a.Path) {
				t.Errorf("the parent was asked for an image of its own origin: %q", asked)
			}
		})
	}
}

// TestRefusesSwitchesItCannotRead: a flag that is no list of switches stops the
// run before it copies.
func TestRefusesSwitchesItCannotRead(t *testing.T) {
	x := newFixture(t)
	t.Setenv("RELEASE_PUBLIC_KEY_B64", x.keyB64)
	_, err := Main(context.Background(), []string{"--version", version, "--from", x.origin.host(), "--to", x.dest.host(), "--release-path", relPath,
		"--from-ca", filepath.Clean(x.origin.ca), "--to-ca", filepath.Clean(x.dest.ca), "--capabilities", "EMBEDDINGS"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--capabilities: ") {
		t.Fatal(err)
	}
	if got := x.dest.state(); len(got) != 0 {
		t.Fatalf("it copied %q", got)
	}
}
