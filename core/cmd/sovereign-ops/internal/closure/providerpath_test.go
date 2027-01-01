package closure

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

const (
	// formerProviders is the path under which every release before the packages of
	// two platforms lists them, and the one path of the origin at which every
	// version of the copy reads a provider package, by its digest (placesOf).
	formerProviders = "openova-io/tofu-providers"
	provider        = "hashicorp/aws"
	providerVersion = "5.100.0"
	nextVersion     = "1.2.4"
)

// listedProviders is the path under which a release of this tree lists the
// packages: the value set the release is built with.
func listedProviders(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../../../../tests/fixtures/variables/today.env")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "REGISTRY_PATH_TOFU_PROVIDERS="); ok {
			return v
		}
	}
	t.Fatal("the value set names no REGISTRY_PATH_TOFU_PROVIDERS")
	return ""
}

// twoReleases is an origin that holds release A (version), which lists the
// provider's index of amd64 alone, and, after publishB, release B
// (nextVersion), which lists the same version of the provider as an index of
// both platforms.
type twoReleases struct {
	*world
	path string // where release B lists the provider
	a, b release.Artifact
}

func newTwoReleases(t *testing.T) *twoReleases {
	t.Helper()
	x := &twoReleases{world: newWorld(t), path: listedProviders(t) + "/" + provider}
	x.a = x.pack(formerProviders+"/"+provider, []string{providerVersion}, "amd64")
	x.publish(t, version, append(slices.Clone(x.arts), x.a), "stable")
	return x
}

// pack stores the provider's index with the zips of archs at repo of the
// origin, under each of tags.
func (x *twoReleases) pack(repo string, tags []string, archs ...string) release.Artifact {
	var b []byte
	x.origin.locked(func() {
		blob := func(mt, text string) map[string]any {
			return map[string]any{"mediaType": mt, "digest": x.origin.putBlob(repo, []byte(text)), "size": len(text)}
		}
		var ms []any
		for _, arch := range archs {
			m, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": ociManifestType, "config": blob("application/vnd.oci.empty.v1+json", "{}"),
				"layers": []any{blob("archive/zip", "the zip for "+arch)}})
			ms = append(ms, map[string]any{"mediaType": ociManifestType, "digest": x.origin.put(repo, digest(m), ociManifestType, m), "size": len(m),
				"platform": map[string]string{"os": "linux", "architecture": arch}})
		}
		b, _ = json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": ociIndexType, "artifactType": "application/vnd.opentofu.provider", "manifests": ms})
		for _, tag := range tags {
			x.origin.put(repo, tag, ociIndexType, b)
		}
	})
	return release.Artifact{Path: repo, Digest: digest(b), Kind: release.KindTofuProvider, Tags: []string{providerVersion}}
}

// publishB does what the workflow mirror-tofu-providers does before a release:
// the index of both platforms at the path the release lists, under its version,
// and at the former path under a tag of its own digest; then the release.
func (x *twoReleases) publishB(t *testing.T) {
	t.Helper()
	x.b = x.pack(x.path, []string{providerVersion}, "amd64", "arm64")
	at := x.pack(formerProviders+"/"+provider, []string{"digest-" + strings.TrimPrefix(x.b.Digest, "sha256:")}, "amd64", "arm64")
	if at.Digest != x.b.Digest {
		t.Fatal("the two paths of the origin do not hold one index")
	}
	x.publish(t, nextVersion, append(slices.Clone(x.arts), x.b), "stable")
}

// copyInto runs the copy as step 03 of the cutover and release-sync run it,
// from the registry from into to.
func (x *twoReleases) copyInto(ctx context.Context, t *testing.T, v string, from, to *fake) ([]string, error) {
	t.Helper()
	t.Setenv("RELEASE_PUBLIC_KEY_B64", x.keyB64)
	projects := map[string]string{x.origin.host(): "proxy-ghcr", from.host(): "", xpkgName: ""}
	projects[x.origin.host()] = "proxy-ghcr"
	return Main(ctx, []string{"--proxy-projects", jsonOf(t, projects), "--xpkg-path", "proxy-xpkg", "--version", v,
		"--from", from.host(), "--to", to.host(), "--release-path", relPath, "--from-ca", from.ca, "--to-ca", to.ca}, io.Discard)
}

func (x *twoReleases) mustCopy(t *testing.T, v string, from, to *fake) []string {
	t.Helper()
	ev, err := x.copyInto(context.Background(), t, v, from, to)
	if err != nil {
		t.Fatalf("release %s is not copied (transient %v): %v", v, errors.Is(err, ops.ErrTransient), err)
	}
	return ev
}

// holds fails unless the registry to verifies release v whole, holds its bill,
// and answers the provider at the path the release lists, under its version,
// byte for byte as listed, with the zip of each of archs.
func (x *twoReleases) holds(t *testing.T, to *fake, v string, a release.Artifact, archs ...string) {
	t.Helper()
	if ev, err := Main(context.Background(), []string{"--version", v, "--verify-only", "--to", to.host(), "--release-path", relPath, "--to-ca", to.ca}, io.Discard); err != nil {
		t.Errorf("release %s does not verify: %q, %v", v, ev, err)
	}
	to.locked(func() {
		if to.tags[bomRepo][v] == "" {
			t.Errorf("the bill of release %s is not there", v)
		}
		if d := to.tags[a.Path][providerVersion]; d != a.Digest {
			t.Errorf("%s:%s is %q; release %s lists %s", a.Path, providerVersion, d, v, a.Digest)
		}
		var index struct {
			Manifests []struct {
				Digest   string `json:"digest"`
				Platform struct {
					Architecture string `json:"architecture"`
				} `json:"platform"`
			} `json:"manifests"`
		}
		b := to.manifests[a.Path][a.Digest].b
		if err := json.Unmarshal(b, &index); err != nil || digest(b) != a.Digest {
			t.Fatalf("%s@%s is not the listed index: %v", a.Path, a.Digest, err)
		}
		var got []string
		for _, m := range index.Manifests {
			if _, ok := to.manifests[a.Path][m.Digest]; ok {
				got = append(got, m.Platform.Architecture)
			}
		}
		if !slices.Equal(got, archs) {
			t.Errorf("%s of release %s holds the zips of %v, want %v", a.Path, v, got, archs)
		}
	})
}

// INF-642: an installation that holds a release copies the next one, whose
// provider package of the same version has another content. A tag of a release
// never moves (Options.tag), so the package has another path; the release
// before stays whole at the origin and in the installation, a second copy
// writes nothing, and a child of the installation gets both releases from it.
func TestTheNextReleaseWithAnotherProviderPackageIsCopied(t *testing.T) {
	x := newTwoReleases(t)
	x.mustCopy(t, version, x.origin, x.dest)
	x.holds(t, x.dest, version, x.a, "amd64")
	before := x.origin.state()

	x.publishB(t)
	x.mustCopy(t, nextVersion, x.origin, x.dest)
	x.holds(t, x.dest, nextVersion, x.b, "amd64", "arm64")
	x.holds(t, x.dest, version, x.a, "amd64")
	after := x.origin.state()
	for _, s := range before {
		if !strings.HasPrefix(s, "tag "+bomRepo+":stable ") && !slices.Contains(after, s) {
			t.Errorf("the origin no longer holds %q of release %s", s, version)
		}
	}

	x.dest.clearLog()
	ev := x.mustCopy(t, nextVersion, x.origin, x.dest)
	if _, writes := x.dest.log(); len(writes) != 0 || !has(ev, ": 0 artifacts copied by digest") {
		t.Errorf("the second copy of release %s wrote %q; evidence %q", nextVersion, writes, ev)
	}

	// Release A into an empty registry, after B was published.
	late := newFake(t)
	x.mustCopy(t, version, x.origin, late)
	x.holds(t, late, version, x.a, "amd64")

	child := newFake(t)
	x.mustCopy(t, version, x.dest, child)
	x.mustCopy(t, nextVersion, x.dest, child)
	x.holds(t, child, version, x.a, "amd64")
	x.holds(t, child, nextVersion, x.b, "amd64", "arm64")
}

// An installation whose first release is B.
func TestAnInstallationStartsAtTheNewProviderPath(t *testing.T) {
	x := newTwoReleases(t)
	x.publishB(t)
	x.mustCopy(t, nextVersion, x.origin, x.dest)
	x.holds(t, x.dest, nextVersion, x.b, "amd64", "arm64")
}

// A copy of B that is cut at any of its writes, over an installation that holds
// A, leaves A whole and goes on at the next run.
func TestACutCopyOfTheNextReleaseGoesOn(t *testing.T) {
	x := newTwoReleases(t)
	x.publishB(t)
	for n := 1; ; n++ {
		dest := newFake(t)
		x.mustCopy(t, version, x.origin, dest)
		dest.clearLog()
		ctx, cancel := context.WithCancel(context.Background())
		cut := false
		dest.locked(func() {
			dest.failWrite = func(w int) bool {
				if w >= n {
					cut = true
					cancel()
				}
				return cut
			}
		})
		_, err := x.copyInto(ctx, t, nextVersion, x.origin, dest)
		cancel()
		dest.locked(func() { dest.failWrite = nil })
		if cut == (err == nil) {
			t.Fatalf("cut at write %d: %v, error %v", n, cut, err)
		}
		x.holds(t, dest, version, x.a, "amd64")
		if cut {
			x.mustCopy(t, nextVersion, x.origin, dest)
		}
		x.holds(t, dest, version, x.a, "amd64")
		x.holds(t, dest, nextVersion, x.b, "amd64", "arm64")
		if !cut {
			if n < 6 {
				t.Errorf("the copy of the next release takes only %d writes", n-1)
			}
			return
		}
	}
}
