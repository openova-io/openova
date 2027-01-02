package bundle

import (
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// The copy of a release in one file brings the signature and the bill of materials
// of each platform of an image to the registry it is loaded into, and a file that
// lacks those of one platform is not loaded.
func TestTheFileCarriesTheProofOfEachPlatform(t *testing.T) {
	const appRepo = "openova-io/openova/app"
	o := newOrigin(t)
	var each []descriptor
	for _, arch := range []string{"amd64", "arm64"} {
		d := o.manifest(appRepo, "application/vnd.oci.image.config.v1+json", `{"app":"`+arch+`"}`, layerType, "app for "+arch)
		o.sign(appRepo, d.Digest, o.key)
		o.put(appRepo, attTag(d.Digest), manifestType, map[string]any{"schemaVersion": 2, "mediaType": manifestType,
			"config": o.blob("application/vnd.oci.image.config.v1+json", "{}"), "layers": []descriptor{o.blob("application/vnd.dsse.envelope.v1+json", "the bill of "+arch)}})
		each = append(each, d)
	}
	index := o.put(appRepo, "", ociIndex, map[string]any{"schemaVersion": 2, "mediaType": ociIndex, "manifests": each}).Digest
	o.sign(appRepo, index, o.key)
	o.publishListing("1.2.4", []release.Artifact{{Path: appRepo, Digest: index, Kind: release.KindImage, Tags: []string{"1.0.0"}}})
	out, _ := makeBundle(t, o, "1.2.4")

	s, addr := newTarget(t)
	ev, err := load(out, addr)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(ev, func(e string) bool {
		return strings.Contains(e, "1 images carry the signature and the bill of materials of each platform")
	}) {
		t.Errorf("evidence %q", ev)
	}
	for _, d := range append(each, descriptor{Digest: index}) {
		if tagOf(s, appRepo, sigTag(d.Digest)) == "" || (d.Digest != index && tagOf(s, appRepo, attTag(d.Digest)) == "") {
			t.Errorf("the region's registry lacks the signature or the bill of %s", d.Digest)
		}
	}

	o.s.mu.Lock()
	delete(o.s.tags, appRepo+":"+sigTag(each[1].Digest))
	o.s.mu.Unlock()
	_, err = MakeMain(t.Context(), []string{"--version", "1.2.4", "--from", o.addr, "--from-scheme", "http", "--release-path", relPath, "--output", t.TempDir() + "/b.tar"}, t.Output())
	if err == nil || !strings.Contains(err.Error(), each[1].Digest+" has no signature") {
		t.Errorf("a file without the signature of one platform: %v", err)
	}
}

func attTag(d string) string { return strings.TrimSuffix(sigTag(d), ".sig") + ".att" }
