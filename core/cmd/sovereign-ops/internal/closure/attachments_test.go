package closure

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

const appRepo = "openova-io/openova/app"

var two = []string{"linux/amd64", "linux/arm64"}

// bill stores the attestation of the bill of materials text beside repo@d, as
// cosign attest does: a manifest of one layer at the tag sha256-<hex>.att.
func (f *fake) bill(repo, d, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg, b := []byte("{}"), []byte(text)
	m, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": ociManifestType,
		"config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": f.putBlob(repo, cfg), "size": len(cfg)},
		"layers": []any{map[string]any{"mediaType": "application/vnd.dsse.envelope.v1+json", "digest": f.putBlob(repo, b), "size": len(b)}}})
	f.put(repo, attachmentTag(d, ".att"), ociManifestType, m)
}

// drop takes the attachment suffix of d away.
func (f *fake) drop(repo, d, suffix string) {
	f.locked(func() { delete(f.tags[repo], attachmentTag(d, suffix)) })
}

// app is a release that lists an image of our own for two platforms, signed as the
// build signs it: each platform with its bill, then the whole.
type app struct {
	*fixture
	index string
	of    map[string][2]string
}

func newApp(t *testing.T, names ...string) *app {
	t.Helper()
	a := &app{fixture: newFixture(t)}
	a.index, a.of = a.origin.platforms(appRepo, "app", names...)
	for p, d := range a.of {
		a.origin.sign(appRepo, d[0], d[0], a.key)
		a.origin.bill(appRepo, d[0], "the bill of "+p)
	}
	a.origin.sign(appRepo, a.index, a.index, a.key)
	a.origin.bill(appRepo, a.index, "every bill")
	a.publish(t, version, slices.Concat(a.arts, []release.Artifact{{Path: appRepo, Digest: a.index, Kind: release.KindImage, Tags: []string{"1.0.0"}}}))
	a.origin.clearLog()
	return a
}

// proves reads from f alone that the platform p of the image is signed with key and what its bill is.
func (a *app) proves(t *testing.T, f *fake, p string) {
	t.Helper()
	r, d := f.client(f.login), a.of[p][0]
	if err := verifySigned(context.Background(), r, appRepo, d, a.opts(t).Key); err != nil {
		t.Errorf("%s: %v", p, err)
	}
	b, _, _, err := r.manifest(context.Background(), appRepo, attachmentTag(d, ".att"))
	if err != nil {
		t.Errorf("%s has no bill of materials: %v", p, err)
		return
	}
	var m struct{ Layers []descriptor }
	if err := json.Unmarshal(b, &m); err != nil || len(m.Layers) != 1 {
		t.Fatalf("%s: the attestation %s, %v", p, b, err)
	}
	if text, err := r.blobBytes(context.Background(), appRepo, m.Layers[0].Digest); err != nil || string(text) != "the bill of "+p {
		t.Errorf("%s: the bill is %q, %v", p, text, err)
	}
}

// The copy of an image for two platforms proves both from the second registry,
// with the first one gone. A second run writes nothing, and a copy made before the
// attachments of the platforms were carried gets them.
func TestCarriesTheProofOfEachPlatform(t *testing.T) {
	a := newApp(t, two...)
	o := a.opts(t)
	ev, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if !has(ev, "; 1 images carry the signature and the bill of materials of each platform") {
		t.Errorf("evidence %q", ev)
	}
	a.dest.clearLog()
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if _, writes := a.dest.log(); len(writes) != 0 {
		t.Errorf("a second run wrote %q", writes)
	}
	whole := a.dest.state()
	for _, p := range two {
		a.dest.drop(appRepo, a.of[p][0], ".sig")
		a.dest.drop(appRepo, a.of[p][0], ".att")
	}
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if got := a.dest.state(); !slices.Equal(got, whole) {
		t.Errorf("after the repair the registry holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(whole, "\n"))
	}

	a.origin.srv.Close()
	for _, p := range two {
		a.proves(t, a.dest, p)
	}
	o.From, o.VerifyOnly = nil, true
	if _, err := Run(context.Background(), o); err != nil {
		t.Errorf("the copy does not verify without its origin: %v", err)
	}
}

// What one platform lacks refuses the image: at the copy, before the bill of the
// release is written, and at the check of a registry that lost it.
func TestRefusesAnImageOfWhichOnePlatformIsNotProven(t *testing.T) {
	other, _ := newKey(t)
	for name, c := range map[string]struct {
		take func(f *fake, repo, d string)
		want string
	}{
		"no signature":             {func(f *fake, repo, d string) { f.drop(repo, d, ".sig") }, "has no signature"},
		"no bill of materials":     {func(f *fake, repo, d string) { f.drop(repo, d, ".att") }, "has no bill of materials"},
		"a signature of another":   {func(f *fake, repo, d string) { f.sign(repo, d, d, other) }, "verifies with the release key"},
		"a signature of the whole": {nil, "verifies with the release key"},
	} {
		for _, p := range two {
			t.Run(name+" "+p, func(t *testing.T) {
				a := newApp(t, two...)
				take := c.take
				if take == nil {
					take = func(f *fake, repo, d string) { f.sign(repo, d, a.index, a.key) }
				}
				good := newFake(t)
				o := a.opts(t)
				o.To = good.client("")
				if _, err := Run(context.Background(), o); err != nil {
					t.Fatal(err)
				}
				take(good, appRepo, a.of[p][0])
				o.From, o.VerifyOnly = nil, true
				refused(t, o, p, c.want)

				take(a.origin, appRepo, a.of[p][0])
				refused(t, a.opts(t), p, c.want)
				if has(a.dest.state(), bomRepo) {
					t.Error("the bill of the release was copied all the same")
				}
			})
		}
	}
}

func refused(t *testing.T, o Options, want ...string) {
	t.Helper()
	ev, err := Run(context.Background(), o)
	if err == nil {
		t.Fatalf("passed: %q", ev)
	}
	for _, w := range append(want, appRepo, "the release key signed") {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the error does not say %q: %v", w, err)
		}
	}
	if again(err) {
		t.Errorf("the refusal is tried again: %v", err)
	}
}

// An image of one platform, one of someone else and one signed as a whole only go
// the way they went, and the evidence counts the last.
func TestJudgesOnlyWhatTheReleaseKeySignedForEachPlatform(t *testing.T) {
	const each, whole = "images carry the signature", "; 1 images for several platforms are signed as a whole only"
	t.Run("one platform", func(t *testing.T) {
		a := newApp(t, two[0])
		a.origin.drop(appRepo, a.of[two[0]][0], ".att")
		ev, err := Run(context.Background(), a.opts(t))
		if err != nil || has(ev, each) || has(ev, whole) {
			t.Errorf("%q, %v", ev, err)
		}
		if n := a.origin.tries("HEAD /v2/" + appRepo + "/manifests/" + attachmentTag(a.of[two[0]][0], "")); n != 0 {
			t.Errorf("the origin was asked %d times for attachments of the one platform", n)
		}
	})
	for name, c := range map[string]struct {
		key   func(*app) *ecdsa.PrivateKey // nil: the platforms are not signed
		index func(*app) *ecdsa.PrivateKey
		whole bool
	}{
		"of someone else": {key: func(*app) *ecdsa.PrivateKey { k, _ := newKey(t); return k }, index: func(*app) *ecdsa.PrivateKey { k, _ := newKey(t); return k }},
		"as a whole only": {index: func(a *app) *ecdsa.PrivateKey { return a.key }, whole: true},
	} {
		t.Run(name, func(t *testing.T) {
			a := newApp(t, two...)
			for _, p := range two {
				a.origin.drop(appRepo, a.of[p][0], ".sig")
				a.origin.drop(appRepo, a.of[p][0], ".att")
			}
			if c.key != nil { // one platform of it alone
				a.origin.sign(appRepo, a.of[two[1]][0], a.of[two[1]][0], c.key(a))
			}
			a.origin.sign(appRepo, a.index, a.index, c.index(a))
			ev, err := Run(context.Background(), a.opts(t))
			if err != nil || has(ev, each) || has(ev, whole) != c.whole {
				t.Errorf("%q, %v", ev, err)
			}
			if sig := ":" + attachmentTag(a.of[two[1]][0], ".sig"); has(a.dest.state(), sig) != (c.key != nil) {
				t.Errorf("the signature of the platform: %q", a.dest.state())
			}
		})
	}
}

// A registry that does not answer for one attachment ends neither as a pass nor as
// a refusal: the copy is transient, and the next run finishes it.
func TestAnAttachmentWithoutAnAnswerIsAskedAgain(t *testing.T) {
	boundPauses(t, 2)
	a := newApp(t, two...)
	tag := attachmentTag(a.of[two[1]][0], ".sig")
	a.origin.locked(func() { a.origin.failRead = func(_, ref string) bool { return ref == tag } })
	if ev, err := Run(context.Background(), a.opts(t)); !again(err) {
		t.Fatalf("%q, %v", ev, err)
	}
	if has(a.dest.state(), bomRepo) {
		t.Error("the bill of the release was copied")
	}
	a.origin.locked(func() { a.origin.failRead = nil })
	if _, err := Run(context.Background(), a.opts(t)); err != nil {
		t.Fatal(err)
	}
	a.proves(t, a.dest, two[1])

	// The same of the registry that is checked: no answer is not a missing signature.
	a.dest.locked(func() { a.dest.failRead = func(_, ref string) bool { return ref == tag } })
	o := a.opts(t)
	o.From, o.VerifyOnly = nil, true
	if ev, err := Run(context.Background(), o); !again(err) || strings.Contains(err.Error(), "the release key signed") {
		t.Errorf("the check: %q, %v", ev, err)
	}
}

// An image held for a part of its platforms carries what lies beside the
// manifests it keeps, and nothing of the others or of the whole.
func TestACutCarriesTheAttachmentsOfItsPlatforms(t *testing.T) {
	r := newRegion(t)
	upstream, _ := newKey(t)
	for _, f := range []*fake{r.first, r.second} {
		for _, d := range r.of {
			f.sign(toolAt, d[0], d[0], upstream)
			f.bill(toolAt, d[0], "a bill")
		}
	}
	r.mustRun(t, version, r.dest, "--platforms", "linux/amd64")
	got := r.holds(r.dest)
	for p, d := range r.of {
		for _, s := range []string{".sig", ".att"} {
			if has(got, ":"+attachmentTag(d[0], s)) != (p == "linux/amd64") {
				t.Errorf("%s of %s: %q", s, p, got)
			}
		}
	}
	if has(got, ":"+attachmentTag(r.index, ".sig")) {
		t.Errorf("a cut carries the signature of the whole: %q", got)
	}
	if err := r.verify(t, version, r.dest); err != nil {
		t.Error(err)
	}
}
