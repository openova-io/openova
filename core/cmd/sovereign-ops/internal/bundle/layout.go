package bundle

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// refAnnotation names a manifest of the index: <repository>:<tag>.
	refAnnotation = "org.opencontainers.image.ref.name"
	ociIndex      = "application/vnd.oci.image.index.v1+json"
	layoutFile    = `{"imageLayoutVersion":"1.0.0"}`
	// maxMeta is the largest oci-layout or index.json read.
	maxMeta = 16 << 20
)

var hexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// A bundle is a tar archive of an OCI image layout: the file oci-layout, the
// file index.json and the folder blobs/sha256 with one file per digest. The
// index lists every manifest; a tagged manifest is listed once per tag, its
// annotation org.opencontainers.image.ref.name naming <repository>:<tag>.

// readBundle extracts the bundle at path into a read-only store in dir. It
// takes regular files and folders only, and only the names of an image
// layout: no link, no device, no name that leaves the layout, no name twice.
// Every blob must hash to its name, every manifest the index lists must be
// held with the size the index gives, and every manifest, config and layer a
// manifest names must be in the bundle, so that nothing is missing once
// writes begin.
func readBundle(path, dir string) (*store, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	s, err := newStore(dir, false)
	if err != nil {
		return nil, err
	}
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("the bundle %s %s: refused", path, fmt.Sprintf(format, a...))
	}
	seen := map[string]bool{}
	var layout, index []byte
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("the bundle %s is not a tar archive: %w", path, err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if seen[name] {
			return nil, refuse("names %q twice", h.Name)
		}
		seen[name] = true
		hexName, isBlob := strings.CutPrefix(name, "blobs/sha256/")
		switch {
		case h.Typeflag == tar.TypeDir && (name == "" || name == "." || name == "blobs" || name == "blobs/sha256"):
		case h.Typeflag != tar.TypeReg:
			return nil, refuse("holds %q of type %q: only files and the folders of an image layout are read", h.Name, h.Typeflag)
		case name == "oci-layout":
			layout, err = readMeta(tr)
		case name == "index.json":
			index, err = readMeta(tr)
		case isBlob && hexRe.MatchString(hexName):
			_, err = s.putBlob(tr, "sha256:"+hexName)
		default:
			return nil, refuse("names %q, which is not part of an OCI image layout", h.Name)
		}
		if err != nil {
			return nil, refuse("holds %q, which cannot be read as it is named: %v", h.Name, err)
		}
	}
	var l struct {
		Version string `json:"imageLayoutVersion"`
	}
	if layout == nil || json.Unmarshal(layout, &l) != nil || l.Version != "1.0.0" {
		return nil, refuse("holds no oci-layout of the version 1.0.0")
	}
	var idx struct {
		Manifests []descriptor `json:"manifests"`
	}
	if index == nil || json.Unmarshal(index, &idx) != nil {
		return nil, refuse("holds no index.json")
	}
	bodies := map[string][]byte{}
	for _, m := range idx.Manifests {
		if err := s.index(m, bodies); err != nil {
			return nil, refuse("lists %s: %v", m.Digest, err)
		}
	}
	for d, b := range bodies {
		if err := s.missing(b); err != nil {
			return nil, refuse("is incomplete: %s names what it does not hold, %v", d, err)
		}
	}
	return s, nil
}

func readMeta(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxMeta+1))
	if err == nil && len(b) > maxMeta {
		err = errors.New("larger than 16 MiB")
	}
	return b, err
}

// index takes the manifest m of index.json into s, its body in bodies.
func (s *store) index(m descriptor, bodies map[string][]byte) error {
	if !digestRe.MatchString(m.Digest) || m.MediaType == "" || m.Size > maxManifest {
		return errors.New("not a manifest descriptor with a digest, a media type and a size up to 4 MiB")
	}
	b, err := os.ReadFile(s.blobPath(m.Digest)) // #nosec G304 -- a sha256 digest under the store's folder
	if err != nil || int64(len(b)) != m.Size {
		return fmt.Errorf("the bundle holds no blob of %d bytes at this digest", m.Size)
	}
	if mt := s.media[m.Digest]; mt != "" && mt != m.MediaType {
		return fmt.Errorf("listed as %s and as %s", mt, m.MediaType)
	}
	s.media[m.Digest], bodies[m.Digest] = m.MediaType, b
	ref, ok := m.Annotations[refAnnotation]
	if !ok {
		return nil
	}
	i := strings.LastIndex(ref, ":")
	if i < 0 || !repoRe.MatchString(ref[:i]) || !tagRe.MatchString(ref[i+1:]) {
		return fmt.Errorf("the name %q is not <repository>:<tag>", ref)
	}
	if d := s.tags[ref]; d != "" && d != m.Digest {
		return fmt.Errorf("the name %q is listed for %s too", ref, d)
	}
	s.tags[ref] = m.Digest
	return nil
}

// tagsOf returns the tags of repo, sorted.
func (s *store) tagsOf(repo string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for ref := range s.tags {
		if t, ok := strings.CutPrefix(ref, repo+":"); ok {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// write writes s as a bundle to path: to a file beside it, renamed to path
// once whole. Every byte is a function of the content: names in order,
// owner 0, time 0.
func (s *store) write(path string) (manifests, blobs int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var idx []descriptor
	tagged := map[string]bool{}
	for ref, d := range s.tags {
		idx, tagged[d] = append(idx, descriptor{MediaType: s.media[d], Digest: d, Annotations: map[string]string{refAnnotation: ref}}), true
	}
	for d, mt := range s.media {
		if !tagged[d] {
			idx = append(idx, descriptor{MediaType: mt, Digest: d})
		}
	}
	for i := range idx {
		st, err := os.Stat(s.blobPath(idx[i].Digest))
		if err != nil {
			return 0, 0, err
		}
		idx[i].Size = st.Size()
	}
	sort.Slice(idx, func(i, j int) bool {
		a, b := idx[i].Annotations[refAnnotation], idx[j].Annotations[refAnnotation]
		if (a == "") != (b == "") {
			return a != ""
		}
		return a < b || (a == b && idx[i].Digest < idx[j].Digest)
	})
	index, err := json.MarshalIndent(struct {
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		Manifests     []descriptor `json:"manifests"`
	}{2, ociIndex, idx}, "", "  ")
	if err != nil {
		return 0, 0, err
	}
	entries, err := os.ReadDir(filepath.Join(s.dir, "blobs", "sha256"))
	if err != nil {
		return 0, 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".bundle-")
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	tw := tar.NewWriter(tmp)
	err = errors.Join(tarFile(tw, "oci-layout", []byte(layoutFile+"\n")), tarFile(tw, "index.json", append(index, '\n')),
		tarDir(tw, "blobs/"), tarDir(tw, "blobs/sha256/"))
	for _, e := range entries {
		if err == nil {
			err = tarBlob(tw, filepath.Join(s.dir, "blobs", "sha256", e.Name()), "blobs/sha256/"+e.Name())
		}
	}
	if err = errors.Join(err, tw.Close(), tmp.Close()); err != nil {
		return 0, 0, err
	}
	return len(idx), len(entries), os.Rename(tmp.Name(), path)
}

func header(name string, size int64, typ byte, mode int64) *tar.Header {
	return &tar.Header{Name: name, Size: size, Typeflag: typ, Mode: mode, ModTime: time.Unix(0, 0).UTC(), Format: tar.FormatPAX}
}

func tarDir(tw *tar.Writer, name string) error {
	return tw.WriteHeader(header(name, 0, tar.TypeDir, 0o755))
}

func tarFile(tw *tar.Writer, name string, b []byte) error {
	if err := tw.WriteHeader(header(name, int64(len(b)), tar.TypeReg, 0o644)); err != nil {
		return err
	}
	_, err := tw.Write(b)
	return err
}

func tarBlob(tw *tar.Writer, src, name string) error {
	f, err := os.Open(filepath.Clean(src))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(header(name, st.Size(), tar.TypeReg, 0o644)); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}
