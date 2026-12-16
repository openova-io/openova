package bundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxManifest is the largest manifest the store takes, as closure-copy reads.
const maxManifest = 4 << 20

var (
	digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	repoRe   = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
	tagRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
)

// store is the content of a registry in a folder: every blob and manifest by
// digest under blobs/sha256/<hex>, as an OCI image layout keeps them, the
// media type of each manifest, and the tags as <repository>:<tag>. Content
// is addressed by digest only, so a digest written under one repository is
// read under any: one store holds every repository of a release. A manifest
// is taken only when every manifest, config and layer it names is already
// held (a layer that may not be distributed excepted), so a store is never
// incomplete.
type store struct {
	dir      string
	writable bool // whether the registry API may write; a bundle being read is served read-only

	mu      sync.Mutex
	media   map[string]string // manifest digest -> media type
	tags    map[string]string // <repository>:<tag> -> digest
	uploads map[string]string // upload id -> repository
	seq     int
}

func newStore(dir string, writable bool) (*store, error) {
	for _, d := range []string{filepath.Join(dir, "blobs", "sha256"), filepath.Join(dir, "partial")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	return &store{dir: dir, writable: writable, media: map[string]string{}, tags: map[string]string{}, uploads: map[string]string{}}, nil
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *store) blobPath(d string) string {
	return filepath.Join(s.dir, "blobs", "sha256", strings.TrimPrefix(d, "sha256:"))
}

func (s *store) hasBlob(d string) bool {
	st, err := os.Stat(s.blobPath(d))
	return err == nil && st.Mode().IsRegular()
}

// putBlob writes what r holds as the blob d, and only if it hashes to d.
func (s *store) putBlob(r io.Reader, d string) (int64, error) {
	if !digestRe.MatchString(d) {
		return 0, fmt.Errorf("%q is not a sha256 digest", d)
	}
	f, err := os.CreateTemp(filepath.Join(s.dir, "partial"), "blob-")
	if err != nil {
		return 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), r)
	if err = errors.Join(err, f.Close()); err == nil && "sha256:"+hex.EncodeToString(h.Sum(nil)) != d {
		err = fmt.Errorf("the content does not hash to %s", d)
	}
	if err == nil {
		err = os.Rename(f.Name(), s.blobPath(d))
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return 0, err
	}
	return n, nil
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// missing returns what the manifest b names and the store does not hold:
// a child manifest, its config or a layer. A layer that may not be
// distributed is not copied by closure-copy, so it is not asked for.
func (s *store) missing(b []byte) error {
	var m struct {
		Manifests []descriptor `json:"manifests"`
		Config    *descriptor  `json:"config"`
		Layers    []descriptor `json:"layers"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("not a manifest: %w", err)
	}
	for _, c := range m.Manifests {
		if _, ok := s.media[c.Digest]; !ok || !digestRe.MatchString(c.Digest) {
			return fmt.Errorf("the manifest %s is not held", c.Digest)
		}
	}
	blobs := m.Layers
	if m.Config != nil {
		blobs = append([]descriptor{*m.Config}, blobs...)
	}
	for _, l := range blobs {
		if strings.Contains(l.MediaType, "nondistributable") || strings.Contains(l.MediaType, "foreign") {
			continue
		}
		if !digestRe.MatchString(l.Digest) || !s.hasBlob(l.Digest) {
			return fmt.Errorf("the blob %s is not held", l.Digest)
		}
	}
	return nil
}

// putManifest takes b, of media type mt, as repo:ref (ref a tag or the
// digest of b) and returns its digest. The caller holds s.mu.
func (s *store) putManifest(repo, ref, mt string, b []byte) (string, error) {
	d := digestOf(b)
	switch {
	case !repoRe.MatchString(repo):
		return "", fmt.Errorf("%q is not a repository name", repo)
	case mt == "":
		return "", errors.New("the manifest names no media type")
	case digestRe.MatchString(ref) && ref != d:
		return "", fmt.Errorf("the manifest hashes to %s, not to %s", d, ref)
	case !digestRe.MatchString(ref) && !tagRe.MatchString(ref):
		return "", fmt.Errorf("%q is not a tag", ref)
	case s.media[d] != "" && s.media[d] != mt:
		return "", fmt.Errorf("%s is held as %s, not as %s", d, s.media[d], mt)
	}
	if err := s.missing(b); err != nil {
		return "", fmt.Errorf("%s/%s: %w", repo, ref, err)
	}
	if _, err := s.putBlob(bytes.NewReader(b), d); err != nil {
		return "", err
	}
	s.media[d] = mt
	if ref != d {
		s.tags[repo+":"+ref] = d
	}
	return d, nil
}

// serve answers the registry API of s, plain HTTP on a loopback address,
// until the returned stop is called.
func serve(s *store) (string, func(), error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = srv.Serve(l) }()
	return l.Addr().String(), func() { _ = srv.Close() }, nil
}

// ServeHTTP is the part of the distribution API closure-copy uses: read a
// manifest or a blob, and, when the store is writable, upload a blob and put
// a manifest.
func (s *store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/v2/")
	switch {
	case r.URL.Path == "/v2/" || r.URL.Path == "/v2":
		w.WriteHeader(http.StatusOK)
	case !ok:
		http.NotFound(w, r)
	case strings.Contains(rest, "/manifests/"):
		i := strings.LastIndex(rest, "/manifests/")
		s.manifestRoute(w, r, rest[:i], rest[i+len("/manifests/"):])
	case strings.Contains(rest, "/blobs/uploads/"):
		i := strings.LastIndex(rest, "/blobs/uploads/")
		s.uploadRoute(w, r, rest[:i], rest[i+len("/blobs/uploads/"):])
	case strings.Contains(rest, "/blobs/"):
		i := strings.LastIndex(rest, "/blobs/")
		s.blobRoute(w, r, rest[i+len("/blobs/"):])
	default:
		http.NotFound(w, r)
	}
}

func (s *store) manifestRoute(w http.ResponseWriter, r *http.Request, repo, ref string) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.mu.Lock()
		d := ref
		if !digestRe.MatchString(ref) {
			d = s.tags[repo+":"+ref]
		}
		mt := s.media[d]
		s.mu.Unlock()
		if mt == "" {
			http.NotFound(w, r)
			return
		}
		b, err := os.ReadFile(s.blobPath(d)) // #nosec G304 -- d is a digest the store holds
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", mt)
		w.Header().Set("Docker-Content-Digest", d)
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	case http.MethodPut:
		if !s.writable {
			http.Error(w, "the bundle is read-only", http.StatusMethodNotAllowed)
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, maxManifest+1))
		if err != nil || len(b) > maxManifest {
			http.Error(w, "the manifest is unreadable or larger than 4 MiB", http.StatusRequestEntityTooLarge)
			return
		}
		s.mu.Lock()
		d, err := s.putManifest(repo, ref, r.Header.Get("Content-Type"), b)
		s.mu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Docker-Content-Digest", d)
		w.Header().Set("Location", "/v2/"+repo+"/manifests/"+d)
		w.WriteHeader(http.StatusCreated)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *store) blobRoute(w http.ResponseWriter, r *http.Request, d string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !digestRe.MatchString(d) || !s.hasBlob(d) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(s.blobPath(d)) // #nosec G304 -- d is a sha256 digest the store holds
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", d)
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	if r.Method == http.MethodGet {
		_, _ = io.Copy(w, f)
	}
}

// uploadRoute takes a blob in two requests, as closure-copy sends it: POST
// opens an upload, PUT ?digest= sends the whole blob.
func (s *store) uploadRoute(w http.ResponseWriter, r *http.Request, repo, id string) {
	if !s.writable {
		http.Error(w, "the bundle is read-only", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	open := id != "" && s.uploads[id] == repo
	s.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && id == "" && repoRe.MatchString(repo):
		s.mu.Lock()
		s.seq++
		id = strconv.Itoa(s.seq)
		s.uploads[id] = repo
		s.mu.Unlock()
		w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+id)
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPut && open:
		d := r.URL.Query().Get("digest")
		if _, err := s.putBlob(r.Body, d); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		delete(s.uploads, id)
		s.mu.Unlock()
		w.Header().Set("Docker-Content-Digest", d)
		w.Header().Set("Location", "/v2/"+repo+"/blobs/"+d)
		w.WriteHeader(http.StatusCreated)
	default:
		http.NotFound(w, r)
	}
}
