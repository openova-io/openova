package bundle

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

const (
	relPath      = "openova-io/release"
	bomRepo      = relPath + "/catalyst-bom"
	kitRepo      = relPath + "/catalyst-kit"
	imgRepo      = "openova-io/proxy/cilium"
	chartRep     = "openova-io/bp-cilium"
	manifestType = "application/vnd.oci.image.manifest.v1+json"
	layerType    = "application/vnd.oci.image.layer.v1.tar"
)

// origin is a registry holding signed releases, as the release pipeline
// publishes them: an image index of two images and a chart, each with an
// upstream signature, the kit and the bill signed with the release key.
type origin struct {
	t           *testing.T
	s           *store
	addr        string
	key         *ecdsa.PrivateKey
	keyB64      string
	img, chart  string
	kit, imgArm string
}

func newOrigin(t *testing.T) *origin {
	t.Helper()
	s, err := newStore(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	o := &origin{t: t, s: s}
	o.key, o.keyB64 = newKey(t)
	upstream, _ := newKey(t)
	amd := o.manifest(imgRepo, "application/vnd.oci.image.config.v1+json", `{"arch":"amd64"}`, layerType, "amd64 layer")
	arm := o.manifest(imgRepo, "application/vnd.oci.image.config.v1+json", `{"arch":"arm64"}`, layerType, "arm64 layer")
	o.imgArm = arm.Digest
	o.img = o.put(imgRepo, "", ociIndex, map[string]any{"schemaVersion": 2, "mediaType": ociIndex, "manifests": []descriptor{amd, arm}}).Digest
	o.sign(imgRepo, o.img, upstream)
	o.chart = o.manifest(chartRep, "application/vnd.cncf.helm.config.v1+json", "{}", "application/vnd.cncf.helm.chart.content.v1.tar+gzip", "chart tgz").Digest
	o.sign(chartRep, o.chart, upstream)
	o.kit = o.manifest(kitRepo, "application/vnd.cncf.flux.config.v1+json", "{}", "application/vnd.cncf.flux.content.v1.tar+gzip", "kit tgz").Digest
	o.sign(kitRepo, o.kit, o.key)
	o.publish("1.2.3", "stable")
	addr, stop, err := serve(s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	o.addr = addr
	t.Setenv("RELEASE_PUBLIC_KEY_B64", o.keyB64)
	return o
}

func (o *origin) blob(mt, content string) descriptor {
	d := digestOf([]byte(content))
	if _, err := o.s.putBlob(strings.NewReader(content), d); err != nil {
		o.t.Fatal(err)
	}
	return descriptor{MediaType: mt, Digest: d, Size: int64(len(content))}
}

// put takes the manifest m as repo:ref, ref its digest when empty.
func (o *origin) put(repo, ref, mt string, m any) descriptor {
	b, err := json.Marshal(m)
	if err != nil {
		o.t.Fatal(err)
	}
	if ref == "" {
		ref = digestOf(b)
	}
	o.s.mu.Lock()
	d, err := o.s.putManifest(repo, ref, mt, b)
	o.s.mu.Unlock()
	if err != nil {
		o.t.Fatal(err)
	}
	return descriptor{MediaType: mt, Digest: d, Size: int64(len(b))}
}

func (o *origin) manifest(repo, cfgType, cfg, layer, content string) descriptor {
	return o.put(repo, "", manifestType, map[string]any{"schemaVersion": 2, "mediaType": manifestType,
		"config": o.blob(cfgType, cfg), "layers": []descriptor{o.blob(layer, content)}})
}

// sign writes a cosign signature of repo@d with key, as cosign sign --key does.
func (o *origin) sign(repo, d string, key *ecdsa.PrivateKey) {
	payload := `{"critical":{"identity":{"docker-reference":"x/` + repo + `"},"image":{"docker-manifest-digest":"` + d +
		`"},"type":"cosign container image signature"},"optional":null}`
	sum := sha256.Sum256([]byte(payload))
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		o.t.Fatal(err)
	}
	l := o.blob("application/vnd.dev.cosign.simplesigning.v1+json", payload)
	l.Annotations = map[string]string{"dev.cosignproject.cosign/signature": base64.StdEncoding.EncodeToString(sig)}
	o.put(repo, "sha256-"+strings.TrimPrefix(d, "sha256:")+".sig", manifestType, map[string]any{"schemaVersion": 2, "mediaType": manifestType,
		"config": o.blob("application/vnd.oci.image.config.v1+json", "{}"), "layers": []descriptor{l}})
}

// publish signs and stores the bill of the release v, tagged v and tags,
// listing the image and the chart and any further artifacts.
func (o *origin) publish(v string, tags ...string) {
	o.publishListing(v, nil, tags...)
}

func (o *origin) publishListing(v string, more []release.Artifact, tags ...string) {
	arts := append([]release.Artifact{
		{Path: chartRep, Digest: o.chart, Kind: release.KindChart, Tags: []string{"1.4.2"}},
		{Path: imgRepo, Digest: o.img, Kind: release.KindImage, Tags: []string{"1.16.0"}},
	}, more...)
	rel, err := release.Marshal(release.Release{SchemaVersion: release.SchemaVersion, Version: v, Channel: "stable",
		Kubernetes: release.Kubernetes{Minimum: "v1.31.0", Maximum: "v1.33.99"}, Kit: release.Kit{Path: kitRepo, Digest: o.kit}, Artifacts: arts})
	if err != nil {
		o.t.Fatal(err)
	}
	l := o.blob(layerType, string(rel))
	l.Annotations = map[string]string{"org.opencontainers.image.title": "release.yaml"}
	bom := map[string]any{"schemaVersion": 2, "mediaType": manifestType, "artifactType": "application/vnd.unknown.artifact.v1",
		"config": o.blob("application/vnd.oci.empty.v1+json", "{}"), "layers": []descriptor{l}}
	d := o.put(bomRepo, v, manifestType, bom).Digest
	for _, t := range tags {
		o.put(bomRepo, t, manifestType, bom)
	}
	o.sign(bomRepo, d, o.key)
	o.tag(kitRepo+":"+v, o.kit)
	for _, a := range arts {
		for _, t := range a.Tags {
			o.tag(a.Path+":"+t, a.Digest)
		}
	}
}

// tag points ref at the manifest d, as the release pipeline tags what a bill lists.
func (o *origin) tag(ref, d string) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.media[d] != "" {
		o.s.tags[ref] = d
	}
}

func newKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return k, base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// newTarget is the region's registry: an empty writable store, served.
func newTarget(t *testing.T) (*store, string) {
	t.Helper()
	s, err := newStore(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	addr, stop, err := serve(s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return s, addr
}

// empty says whether s holds nothing: no manifest, no tag, no blob.
func empty(t *testing.T, s *store) bool {
	t.Helper()
	blobs, err := os.ReadDir(filepath.Join(s.dir, "blobs", "sha256"))
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.media) == 0 && len(s.tags) == 0 && len(blobs) == 0
}
