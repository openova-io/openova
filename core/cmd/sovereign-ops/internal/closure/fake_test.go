package closure

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// fake is an OCI registry in memory, served over TLS by httptest. Like a
// real registry it checks every digest it is given, and refuses a manifest
// whose blobs or child manifests it does not hold.
type fake struct {
	t         *testing.T
	srv       *httptest.Server
	ca        string // a PEM file of the server's certificate
	mu        sync.Mutex
	manifests map[string]map[string]stored                          // repo -> digest -> manifest
	tags      map[string]map[string]string                          // repo -> tag -> digest
	blobs     map[string]map[string][]byte                          // repo -> digest -> bytes
	uploads   map[string]string                                     // upload id -> repo
	login     string                                                // when set, every request needs Basic with it, or the Bearer token it gives
	bearer    bool                                                  // the login is asked through a Bearer token service
	reqs      []string                                              // "<method> <path>" of every request, logged before its login is checked
	shakes    atomic.Int32                                          // TLS handshakes begun: a client that refuses the certificate leaves one each
	reads     []string                                              // "GET <repo>@<ref>" of every manifest and blob read
	writes    []string                                              // in order: "blob <repo>@<d>", "manifest <repo>@<d>", "tag <repo>:<t> <d>"
	failWrite func(n int) bool                                      // when it says so, the n-th write (from 1) answers 500
	failRead  func(repo, ref string) bool                           // when it says so, a GET or HEAD of the manifest repo:ref or repo@ref answers 503
	missing   func(repo, ref string) bool                           // when it says so, a GET of the manifest or the blob ref answers 404: a mirror that has not stored it yet
	lie       func(repo, ref string) bool                           // when it says so, a manifest PUT answers 201 and stores nothing, or kept
	kept      []byte                                                // when set, what a lying PUT stores (under its tag) in place of what it was given
	refuse    func(repo, ref string) (code int, after, body string) // when code is set, a GET of the manifest or the blob ref answers it
	tamper    map[string][]byte                                     // digest -> other bytes served for it
	public    bool                                                  // the token service gives a token without a login too
	realm     string                                                // when set, the realm of the Bearer challenge
	uploadAt  string                                                // when set, the base of the upload address a POST answers
	redirect  string                                                // when set, a blob read is redirected to this base, unless it carries back (the way back of a chain)
	projects  []string                                              // when set, a path below any other project answers 401 without a challenge, as Harbor does
	nwrites   int
	page      int // when set, a tag list answers at most this many tags a page
}

// tagList answers the tags of repo in name order after the query's last, at
// most page of them, and names the next page in a Link header as a registry
// does; a repository it does not hold is 404.
func (f *fake) tagList(w http.ResponseWriter, req *http.Request, repo string) {
	held, ok := f.tags[repo]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var all []string
	for t := range held {
		all = append(all, t)
	}
	sort.Strings(all)
	if last := req.URL.Query().Get("last"); last != "" {
		all = all[sort.SearchStrings(all, last+"\x00"):]
	}
	if f.page > 0 && len(all) > f.page {
		all = all[:f.page]
		w.Header().Set("Link", fmt.Sprintf(`</v2/%s/tags/list?n=%d&last=%s>; rel="next"`, repo, f.page, all[f.page-1]))
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": all})
}

type stored struct {
	mt string
	b  []byte
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, manifests: map[string]map[string]stored{}, tags: map[string]map[string]string{},
		blobs: map[string]map[string][]byte{}, uploads: map[string]string{}, tamper: map[string][]byte{}}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	f.srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { f.shakes.Add(1); return nil, nil }}
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	f.ca = filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})
	if err := os.WriteFile(f.ca, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fake) host() string { return strings.TrimPrefix(f.srv.URL, "https://") }

// client is the registry of this fake as closure-copy sees it, trusting its CA.
func (f *fake) client(login string) *registry {
	r, err := newRegistry(f.host(), "https", f.ca, login)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fake) serve(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req.Method+" "+req.URL.Path)
	p := strings.TrimPrefix(req.URL.Path, "/v2/")
	if project, _, below := strings.Cut(p, "/"); below && f.projects != nil && !slices.Contains(f.projects, project) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.login != "" && !f.authorized(w, req) {
		return
	}
	if p == "" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if i := strings.LastIndex(p, "/"); req.Method == http.MethodGet && f.refuse != nil && i > 0 {
		repo := strings.TrimSuffix(strings.TrimSuffix(p[:i], "/manifests"), "/blobs")
		if code, after, body := f.refuse(repo, p[i+1:]); code != 0 {
			if after != "" {
				w.Header().Set("Retry-After", after)
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
			return
		}
	}
	write := req.Method == http.MethodPut || req.Method == http.MethodPost
	if write {
		f.nwrites++
		if f.failWrite != nil && f.failWrite(f.nwrites) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	switch {
	case strings.HasSuffix(p, "/tags/list") && req.Method == http.MethodGet:
		f.tagList(w, req, strings.TrimSuffix(p, "/tags/list"))
	case strings.Contains(p, "/blobs/uploads/"):
		repo, id, _ := strings.Cut(p, "/blobs/uploads/")
		f.upload(w, req, repo, id)
	case strings.Contains(p, "/manifests/"):
		i := strings.LastIndex(p, "/manifests/")
		f.manifest(w, req, p[:i], p[i+len("/manifests/"):])
	case strings.Contains(p, "/blobs/"):
		i := strings.LastIndex(p, "/blobs/")
		repo, d := p[:i], p[i+len("/blobs/"):]
		b, ok := f.blobs[repo][d]
		if !ok || (req.Method == http.MethodGet && f.missing != nil && f.missing(repo, d)) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if req.Method == http.MethodGet && f.redirect != "" && !req.URL.Query().Has("back") {
			http.Redirect(w, req, f.redirect+req.URL.RequestURI(), http.StatusTemporaryRedirect)
			return
		}
		if req.Method == http.MethodGet {
			f.reads = append(f.reads, "GET "+repo+"@"+d)
			if t, ok := f.tamper[d]; ok {
				b = t
			}
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fake) manifest(w http.ResponseWriter, req *http.Request, repo, ref string) {
	if req.Method == http.MethodPut {
		b, _ := io.ReadAll(req.Body)
		d := digest(b)
		if strings.HasPrefix(ref, "sha256:") && ref != d {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var m struct {
			Manifests []descriptor `json:"manifests"`
			Config    *descriptor  `json:"config"`
			Layers    []descriptor `json:"layers"`
		}
		if json.Unmarshal(b, &m) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, c := range m.Manifests {
			if _, ok := f.manifests[repo][c.Digest]; !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		if m.Config != nil {
			m.Layers = append(m.Layers, *m.Config)
		}
		for _, l := range m.Layers {
			if _, ok := f.blobs[repo][l.Digest]; !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		if f.lie != nil && f.lie(repo, ref) {
			b = f.kept
		}
		if b != nil {
			f.put(repo, ref, req.Header.Get("Content-Type"), b)
		}
		w.WriteHeader(http.StatusCreated)
		return
	}
	if f.failRead != nil && f.failRead(repo, ref) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if req.Method == http.MethodGet && f.missing != nil && f.missing(repo, ref) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	d := ref
	if !strings.HasPrefix(ref, "sha256:") {
		d = f.tags[repo][ref]
	}
	s, ok := f.manifests[repo][d]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	b := s.b
	if req.Method == http.MethodGet {
		f.reads = append(f.reads, "GET "+repo+refSep(ref)+ref)
		if t, ok := f.tamper[d]; ok {
			b = t
		}
	}
	w.Header().Set("Content-Type", s.mt)
	w.Header().Set("Docker-Content-Digest", d)
	w.WriteHeader(http.StatusOK)
	if req.Method == http.MethodGet {
		_, _ = w.Write(b)
	}
}

func (f *fake) upload(w http.ResponseWriter, req *http.Request, repo, id string) {
	if req.Method == http.MethodPost {
		id := fmt.Sprintf("u%d", len(f.uploads))
		f.uploads[id] = repo
		w.Header().Set("Location", f.uploadAt+"/v2/"+repo+"/blobs/uploads/"+id+"?_state=x")
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if f.uploads[id] != repo || req.Method != http.MethodPut {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	b, _ := io.ReadAll(req.Body)
	d := req.URL.Query().Get("digest")
	if digest(b) != d || req.URL.Query().Get("_state") != "x" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.putBlob(repo, b)
	f.writes = append(f.writes, "blob "+repo+"@"+d)
	w.WriteHeader(http.StatusCreated)
}

// putBlob and put store without the lock (the caller holds it, or no
// request runs: the fixture is built before the copy).
func (f *fake) putBlob(repo string, b []byte) string {
	if f.blobs[repo] == nil {
		f.blobs[repo] = map[string][]byte{}
	}
	d := digest(b)
	f.blobs[repo][d] = b
	return d
}

func (f *fake) put(repo, ref, mt string, b []byte) string {
	d := digest(b)
	if f.manifests[repo] == nil {
		f.manifests[repo] = map[string]stored{}
		f.tags[repo] = map[string]string{}
	}
	f.manifests[repo][d] = stored{mt, b}
	if strings.HasPrefix(ref, "sha256:") {
		f.writes = append(f.writes, "manifest "+repo+"@"+d) // every write by digest, a write again too
	} else {
		f.tags[repo][ref] = d
		f.writes = append(f.writes, "tag "+repo+":"+ref+" "+d)
	}
	return d
}

// state is every manifest by digest and every tag, sorted: what a registry
// holds, to compare two registries.
func (f *fake) state() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for repo, ms := range f.manifests {
		for d := range ms {
			out = append(out, "manifest "+repo+"@"+d)
		}
		for t, d := range f.tags[repo] {
			out = append(out, "tag "+repo+":"+t+" "+d)
		}
	}
	for repo, bs := range f.blobs {
		for d := range bs {
			out = append(out, "blob "+repo+"@"+d)
		}
	}
	sort.Strings(out)
	return out
}

func (f *fake) clearLog() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads, f.writes, f.reqs, f.nwrites = nil, nil, nil, 0
	f.shakes.Store(0)
}

func (f *fake) log() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reads...), append([]string(nil), f.writes...)
}

// tries counts the requests since clearLog that begin with prefix ("<method> <path>").
func (f *fake) tries(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(slices.DeleteFunc(slices.Clone(f.reqs), func(r string) bool { return !strings.HasPrefix(r, prefix) }))
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return fmt.Sprintf("sha256:%x", sum)
}

// ---- fixture content ----

const (
	ociManifestType = "application/vnd.oci.image.manifest.v1+json"
	ociIndexType    = "application/vnd.oci.image.index.v1+json"
)

// image stores a manifest with a config and the given layers in repo and
// returns its digest.
func (f *fake) image(repo string, layers ...string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg := []byte(`{"repo":"` + repo + `"}`)
	m := map[string]interface{}{"schemaVersion": 2, "mediaType": ociManifestType,
		"config": map[string]interface{}{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": f.putBlob(repo, cfg), "size": len(cfg)}}
	var ls []interface{}
	for _, l := range layers {
		ls = append(ls, map[string]interface{}{"mediaType": "application/vnd.oci.image.layer.v1.tar", "digest": f.putBlob(repo, []byte(l)), "size": len(l)})
	}
	m["layers"] = ls
	b, _ := json.Marshal(m)
	return f.put(repo, digest(b), ociManifestType, b)
}

// platforms stores an index of one manifest per platform, with its build
// attestation, as BuildKit writes them, and returns the digests of the index and
// of each platform's manifest and attestation.
func (f *fake) platforms(repo, what string, names ...string) (string, map[string][2]string) {
	out := map[string][2]string{}
	var ms []any
	for _, n := range names {
		img, att := f.image(repo, what+" for "+n), f.image(repo, "attestation of "+what+" for "+n)
		out[n] = [2]string{img, att}
		os, arch, _ := strings.Cut(n, "/")
		ms = append(ms, map[string]any{"mediaType": ociManifestType, "digest": img, "size": 1, "platform": map[string]string{"os": os, "architecture": arch}},
			map[string]any{"mediaType": ociManifestType, "digest": att, "size": 1, "platform": map[string]string{"os": "unknown", "architecture": "unknown"},
				"annotations": map[string]string{"vnd.docker.reference.type": "attestation-manifest", "vnd.docker.reference.digest": img}})
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := json.MarshalIndent(map[string]any{"schemaVersion": 2, "mediaType": ociIndexType, "manifests": ms}, "", "   ")
	return f.put(repo, digest(b), ociIndexType, b), out
}

// index stores a multi-platform index of the given manifests.
func (f *fake) index(repo string, children ...string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ms []interface{}
	for _, c := range children {
		ms = append(ms, map[string]interface{}{"mediaType": ociManifestType, "digest": c, "size": len(f.manifests[repo][c].b)})
	}
	b, _ := json.Marshal(map[string]interface{}{"schemaVersion": 2, "mediaType": ociIndexType, "manifests": ms})
	return f.put(repo, digest(b), ociIndexType, b)
}

// artifact stores a Flux artifact whose one layer is the tar.gz tgz.
func (f *fake) artifact(repo string, tgz []byte) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg := []byte("{}")
	b, _ := json.Marshal(map[string]interface{}{"schemaVersion": 2, "mediaType": ociManifestType,
		"config": map[string]interface{}{"mediaType": "application/vnd.cncf.flux.config.v1+json", "digest": f.putBlob(repo, cfg), "size": len(cfg)},
		"layers": []interface{}{map[string]interface{}{"mediaType": fluxContent, "digest": f.putBlob(repo, tgz), "size": len(tgz)}}})
	return f.put(repo, digest(b), ociManifestType, b)
}

// sign writes a cosign signature of repo@d with key, as cosign sign --key
// does: a manifest of one simple-signing layer at the tag sha256-<hex>.sig.
// claim is the digest the payload names (d, unless a test lies).
func (f *fake) sign(repo, d, claim string, key *ecdsa.PrivateKey) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	payload := []byte(`{"critical":{"identity":{"docker-reference":"x/` + repo + `"},"image":{"docker-manifest-digest":"` + claim +
		`"},"type":"cosign container image signature"},"optional":null}`)
	sum := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		f.t.Fatal(err)
	}
	cfg := []byte("{}")
	b, _ := json.Marshal(map[string]interface{}{"schemaVersion": 2, "mediaType": ociManifestType,
		"config": map[string]interface{}{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": f.putBlob(repo, cfg), "size": len(cfg)},
		"layers": []interface{}{map[string]interface{}{"mediaType": "application/vnd.dev.cosign.simplesigning.v1+json",
			"digest": f.putBlob(repo, payload), "size": len(payload),
			"annotations": map[string]string{sigAnnotation: base64.StdEncoding.EncodeToString(sig)}}}})
	return f.put(repo, attachmentTag(d, ".sig"), ociManifestType, b)
}

// bom stores release.yaml as catalyst-bom with the given tags.
func (f *fake) bom(repo string, rel []byte, tags ...string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg := []byte("{}")
	b, _ := json.Marshal(map[string]interface{}{"schemaVersion": 2, "mediaType": ociManifestType, "artifactType": "application/vnd.unknown.artifact.v1",
		"config": map[string]interface{}{"mediaType": "application/vnd.oci.empty.v1+json", "digest": f.putBlob(repo, cfg), "size": len(cfg)},
		"layers": []interface{}{map[string]interface{}{"mediaType": "application/vnd.oci.image.layer.v1.tar", "digest": f.putBlob(repo, rel), "size": len(rel),
			"annotations": map[string]string{"org.opencontainers.image.title": "release.yaml"}}}})
	d := f.put(repo, digest(b), ociManifestType, b)
	for _, t := range tags {
		f.put(repo, t, ociManifestType, b)
	}
	return d
}

func newKey(t *testing.T) (*ecdsa.PrivateKey, string) {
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

// authorized answers the login of the fake: Basic with login, or, when
// bearer is set, the Bearer flow of Harbor: a request without the token gets
// a challenge whose realm, /token, gives the token for the login.
func (f *fake) authorized(w http.ResponseWriter, req *http.Request) bool {
	a := req.Header.Get("Authorization")
	if f.bearer && req.URL.Path == "/token" {
		if (a != "Basic "+f.login && (!f.public || a != "")) || req.URL.Query().Get("scope") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		_, _ = w.Write([]byte(`{"token":"tok"}`))
		return false
	}
	if (!f.bearer && a == "Basic "+f.login) || (f.bearer && a == "Bearer tok") {
		return true
	}
	if f.bearer {
		realm := f.srv.URL + "/token"
		if f.realm != "" {
			realm = f.realm
		}
		w.Header().Set("Www-Authenticate", `Bearer realm="`+realm+`",service="fake",scope="repository:x:pull,push"`)
	} else {
		w.Header().Set("Www-Authenticate", `Basic realm="fake"`)
	}
	w.WriteHeader(http.StatusUnauthorized)
	return false
}

// locked runs fn with the fake's lock: a test reads or changes the fake's maps only so.
func (f *fake) locked(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}
