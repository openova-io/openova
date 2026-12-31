package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"time"
)

// source is where pack fetches from: the public model hub, and the registry and
// token service of the public busybox image. All reads are anonymous.
type source struct {
	hub      string
	registry string
	token    string
}

func publicSource() source {
	return source{
		hub:      "https://huggingface.co",
		registry: "https://registry-1.docker.io/v2/library/busybox",
		token:    "https://auth.docker.io/token?service=registry.docker.io&scope=repository:library/busybox:pull",
	}
}

func get(ctx context.Context, url, bearer string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp.Body, nil
}

// copyExact copies r to w and fails unless it is the listed size and SHA-256.
func copyExact(w io.Writer, r io.Reader, what string, size int64, sum string) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(r, size+1))
	if err != nil && n <= size {
		return fmt.Errorf("%s: %w", what, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); n != size || got != sum {
		return fmt.Errorf("%s is not the listed file: it has not the listed %d bytes with SHA-256 %s", what, size, sum)
	}
	return nil
}

// fetchCopyProgram takes the one file out of the busybox layer. The file's own
// SHA-256 is held, so the layer needs no second check.
func fetchCopyProgram(ctx context.Context, src source, c copyProgram) ([]byte, error) {
	body, err := get(ctx, src.token, "")
	if err != nil {
		return nil, err
	}
	var t struct {
		Token string `json:"token"`
	}
	err = json.NewDecoder(body).Decode(&t)
	_ = body.Close()
	if err != nil {
		return nil, fmt.Errorf("read the anonymous token: %w", err)
	}
	layer, err := get(ctx, src.registry+"/blobs/"+c.Layer, t.Token)
	if err != nil {
		return nil, err
	}
	defer func() { _ = layer.Close() }()
	z, err := gzip.NewReader(layer)
	if err != nil {
		return nil, err
	}
	for tr := tar.NewReader(z); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("the layer %s has no file %s", c.Layer, c.Path)
		}
		if err != nil {
			return nil, err
		}
		if path.Clean(h.Name) == c.Path && h.Typeflag == tar.TypeReg {
			var b bytes.Buffer
			err := copyExact(&b, tr, c.Path, c.Size, c.SHA256)
			return b.Bytes(), err
		}
	}
}

// folders gives each folder of the files, parents first.
func folders(files []file) []string {
	seen := map[string]bool{}
	for _, f := range files {
		for d := path.Dir(f.Path); d != "."; d = path.Dir(d) {
			seen[d] = true
		}
	}
	out := make([]string, 0, len(seen))
	for d := range seen {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

func writeLayer(ctx context.Context, w io.Writer, src source, program []byte, m model) error {
	tw := tar.NewWriter(w)
	header := func(h tar.Header) error {
		h.Format, h.ModTime = tar.FormatUSTAR, time.Unix(0, 0)
		return tw.WriteHeader(&h)
	}
	folder := func(name string) error {
		return header(tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o755})
	}
	if err := folder("bin"); err != nil {
		return err
	}
	if err := header(tar.Header{Typeflag: tar.TypeReg, Name: "bin/cp", Mode: 0o755, Size: int64(len(program))}); err != nil {
		return err
	}
	if _, err := tw.Write(program); err != nil {
		return err
	}
	if err := folder("model"); err != nil {
		return err
	}
	for _, d := range folders(m.Files) {
		if err := folder("model/" + d); err != nil {
			return err
		}
	}
	files := append([]file(nil), m.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	for _, f := range files {
		// The owner may write: the copy on the weights volume keeps the mode, and
		// the next start writes over it.
		if err := header(tar.Header{Typeflag: tar.TypeReg, Name: "model/" + f.Path, Mode: 0o644, Size: f.Size}); err != nil {
			return err
		}
		body, err := get(ctx, src.hub+"/"+m.Repository+"/resolve/"+m.Revision+"/"+f.Path, "")
		if err != nil {
			return err
		}
		// The tar writer refuses a byte over the header's size, so a file that is
		// too long is an error here as well.
		err = copyExact(tw, body, f.Path, f.Size, f.SHA256)
		_ = body.Close()
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        descriptor   `json:"config"`
	Layers        []descriptor `json:"layers"`
}

type rootfs struct {
	Type    string   `json:"type"`
	DiffIDs []string `json:"diff_ids"`
}

type imageConfig struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Config       struct {
		Labels map[string]string `json:"Labels"`
	} `json:"config"`
	RootFS rootfs `json:"rootfs"`
}

const (
	manifestType = "application/vnd.oci.image.manifest.v1+json"
	configType   = "application/vnd.oci.image.config.v1+json"
	layerType    = "application/vnd.oci.image.layer.v1.tar"
)

// pack writes the image as an OCI image layout tagged with the model's tag and
// gives the digest of its manifest. The layer goes to the disk as it arrives:
// the largest is over a gigabyte.
func pack(ctx context.Context, src source, c copyProgram, m model, out string) (string, error) {
	if entries, err := os.ReadDir(out); err == nil && len(entries) > 0 {
		return "", fmt.Errorf("%s is not empty", out)
	}
	blobs := filepath.Join(out, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0o750); err != nil {
		return "", err
	}
	program, err := fetchCopyProgram(ctx, src, c)
	if err != nil {
		return "", fmt.Errorf("the copy program: %w", err)
	}

	partial := filepath.Join(out, "layer.partial")
	lf, err := os.Create(partial) //nolint:gosec // G304: a file in the layout folder the caller names
	if err != nil {
		return "", err
	}
	h := sha256.New()
	err = writeLayer(ctx, io.MultiWriter(lf, h), src, program, m)
	if err = errors.Join(err, lf.Close()); err != nil {
		return "", err
	}
	info, err := os.Stat(partial)
	if err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if err := os.Rename(partial, filepath.Join(blobs, sum)); err != nil {
		return "", err
	}

	put := func(mediaType string, v any) (descriptor, error) {
		b, err := json.Marshal(v)
		if err != nil {
			return descriptor{}, err
		}
		s := sha256.Sum256(b)
		x := hex.EncodeToString(s[:])
		return descriptor{MediaType: mediaType, Digest: "sha256:" + x, Size: int64(len(b))}, os.WriteFile(filepath.Join(blobs, x), b, 0o600)
	}
	conf := imageConfig{Architecture: "amd64", OS: "linux", RootFS: rootfs{Type: "layers", DiffIDs: []string{"sha256:" + sum}}}
	conf.Config.Labels = map[string]string{
		"org.opencontainers.image.source":   "https://github.com/openova-io/openova",
		"org.opencontainers.image.url":      "https://huggingface.co/" + m.Repository,
		"org.opencontainers.image.revision": m.Revision,
		"org.opencontainers.image.licenses": m.License,
	}
	cd, err := put(configType, conf)
	if err != nil {
		return "", err
	}
	md, err := put(manifestType, manifest{SchemaVersion: 2, MediaType: manifestType, Config: cd,
		Layers: []descriptor{{MediaType: layerType, Digest: "sha256:" + sum, Size: info.Size()}}})
	if err != nil {
		return "", err
	}
	digest := md.Digest
	md.Annotations = map[string]string{"org.opencontainers.image.ref.name": m.tag()}
	index, err := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []descriptor{md}})
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(out, "index.json"), index, 0o600); err != nil {
		return "", err
	}
	return digest, os.WriteFile(filepath.Join(out, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`), 0o600)
}
