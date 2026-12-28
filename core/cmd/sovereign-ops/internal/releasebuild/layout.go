package releasebuild

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// The media types of a Flux OCI artifact (flux push artifact), which an
// OCIRepository reads.
const (
	ociManifest   = "application/vnd.oci.image.manifest.v1+json"
	fluxConfig    = "application/vnd.cncf.flux.config.v1+json"
	fluxContent   = "application/vnd.cncf.flux.content.v1.tar+gzip"
	refAnnotation = "org.opencontainers.image.ref.name"
	emptyConfig   = "application/vnd.oci.empty.v1+json"
	rawContent    = "application/octet-stream"
)

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// layout is an OCI image layout (oci-layout, index.json, blobs/sha256/) that
// holds the artifacts the builder makes: the kit, one provider pack per cloud
// and the node artifacts. The train pushes each by its reference name, so
// the digest in release.yaml is the digest pushed. Every byte is a function
// of the content: files in name order, owner 0, time 0, mode 0644 or 0755,
// gzip without name or time.
type layout struct {
	dir   string
	index []descriptor
	err   error // the first failed write
}

func (l *layout) blob(b []byte) string {
	sum := sha256.Sum256(b)
	h := hex.EncodeToString(sum[:])
	p := filepath.Join(l.dir, "blobs", "sha256", h)
	if l.err == nil {
		l.err = os.MkdirAll(filepath.Dir(p), 0o750)
	}
	if l.err == nil {
		l.err = os.WriteFile(p, b, 0o600)
	}
	return "sha256:" + h
}

// artifact packs the files under src as a Flux artifact named name:tag and
// returns the digest of its manifest.
func (l *layout) artifact(src, name, tag string, annotations map[string]string) (string, error) {
	var tgz bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&tgz, gzip.BestCompression) // a valid level never fails
	tw := tar.NewWriter(zw)
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, ierr := d.Info()
		b, rerr := os.ReadFile(p) // #nosec G304 -- a file the build wrote or extracted
		rel, lerr := filepath.Rel(src, p)
		if err := errors.Join(ierr, rerr, lerr); err != nil {
			return err
		}
		mode := int64(0o644)
		if info.Mode()&0o111 != 0 {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Mode: mode, Size: int64(len(b)), ModTime: time.Unix(0, 0).UTC(), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err = errors.Join(err, tw.Close(), zw.Close()); err != nil {
		return "", err
	}
	return l.manifest(fluxConfig, fluxContent, tgz.Bytes(), name, tag, annotations)
}

// file puts the file b into the layout as the one layer of name:tag, byte for
// byte: oci_fetch of a first boot stores the layer as it is. The manifest says
// nothing of the release, so its digest is that of the file alone and every
// release that carries the same file publishes the same artifact.
func (l *layout) file(b []byte, name, tag string) (string, error) {
	return l.manifest(emptyConfig, rawContent, b, name, tag, nil)
}

// manifest writes the manifest of one layer, adds it to the index as name:tag
// and returns its digest.
func (l *layout) manifest(configType, layerType string, layer []byte, name, tag string, annotations map[string]string) (string, error) {
	config := []byte("{}")
	m, err := json.Marshal(struct {
		SchemaVersion int               `json:"schemaVersion"`
		MediaType     string            `json:"mediaType"`
		Config        descriptor        `json:"config"`
		Layers        []descriptor      `json:"layers"`
		Annotations   map[string]string `json:"annotations,omitempty"`
	}{2, ociManifest, descriptor{MediaType: configType, Digest: l.blob(config), Size: int64(len(config))},
		[]descriptor{{MediaType: layerType, Digest: l.blob(layer), Size: int64(len(layer))}}, annotations})
	digest := l.blob(m)
	if err = errors.Join(err, l.err); err != nil {
		return "", err
	}
	l.index = append(l.index, descriptor{MediaType: ociManifest, Digest: digest, Size: int64(len(m)), Annotations: map[string]string{refAnnotation: name + ":" + tag}})
	return digest, nil
}

// close writes oci-layout and index.json, the manifests in name order.
func (l *layout) close() error {
	sort.Slice(l.index, func(i, j int) bool {
		return l.index[i].Annotations[refAnnotation] < l.index[j].Annotations[refAnnotation]
	})
	idx, err := json.MarshalIndent(struct {
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		Manifests     []descriptor `json:"manifests"`
	}{2, "application/vnd.oci.image.index.v1+json", l.index}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(l.dir, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`+"\n"), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(l.dir, "index.json"), append(idx, '\n'), 0o600)
}
