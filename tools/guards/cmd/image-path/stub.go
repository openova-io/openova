package main

// The registry stand-in of the self-tests (the Go test of this command and
// scripts/check-mothership-proxy-image-path.sh --self-test). It answers the
// way the origin answered on 20 November 2026:
//
//	*/healthy/app      index -> linux/amd64 child -> config and two layers
//	*/single/app       one manifest, no index
//	*/redirected/app   301 to */healthy/app, tag, digest and blob alike
//	*/damaged/app      the index is served, its linux/amd64 child is unknown
//	*/filling/app      the layers answer 404 to HEAD until -fill-after has
//	                   passed since the first request of a manifest of the repo
//	*/neverfill/app    the layers never fill
//	*/slowfill/app     the first layer is fetched while the request for it is
//	                   held: answered after -fill-after, and stored only when
//	                   the reader waited that long
//	*/neveranswer/app  the request for the first layer is never answered
//	*/getfill/app      one manifest, config and two layers; the second layer
//	                   (67 bytes) answers HEAD with 404 until it was fetched
//	                   by GET once, the way the origin answers for a proxied
//	                   blob it has not stored (20 November 2026: eight blobs
//	                   of two cilium images, 67 to 351 bytes)
//	*/bigfill/app      the same with two such layers: that one of 67 bytes
//	                   and one of 3 GiB (its descriptor says so; the stand-in
//	                   never serves that much)
//	openova-io/openova/<name>  a first-party image at any tag: one image
//	                   manifest, the way the warm-up's copy wrote it before
//	                   24 Nov 2026 (only an index's child); -indexed
//	                   serves it the way ghcr publishes it, an index whose
//	                   linux/amd64 child is that manifest and whose linux/arm64
//	                   child has one layer more; -childless serves the
//	                   index while its child is unknown; -absent names a
//	                   repository the registry lacks; -stale gives it another
//	                   image; -no-config and -no-layer serve the manifest
//	                   while that blob is absent; -remembers answers the
//	                   HEAD of the layer with 200 and its GET with 200 and the
//	                   full Content-Length, sends no byte and closes, as
//	                   distribution does; -remembers-config the same for the
//	                   config; -forgets answers that GET with 404. A blob
//	                   uploaded to the repository is there from then on;
//	                   -no-push refuses the upload with 403
//	proxy-ghcr/openova-io/<name>  the same in the pull-through project (the
//	                   options name the repository without proxy-ghcr/): a
//	                   layer -no-layer lacks is there once it was fetched by GET
//	openova-io/<name>  the same at ghcr, outside the hosted project
//
// Every /v2/ path but the ping needs a Bearer token from /token, which needs
// the Basic login -user/-password when -user is set.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// published is the first-party repository a path of the stand-in serves, at
// ghcr or in a project of the origin.
func published(repo string) (string, bool) {
	name := strings.TrimPrefix(repo, throughPath)
	return name, strings.HasPrefix(name, "openova-io/")
}

var (
	okChild     = "sha256:" + strings.Repeat("a", 64)
	brokenChild = "sha256:" + strings.Repeat("b", 64)
	unknownArm  = "sha256:" + strings.Repeat("d", 64)
	stubConfig  = digestOf("{}")
	stubLayer1  = digestOf("layer")
	stubArm     = digestOf("arm64 layer") // only the arm64 half of a first-party index has it
	stubLayer2  = "sha256:" + strings.Repeat("f", 64)
	stubTiny    = "sha256:" + strings.Repeat("1", 64)
	stubHuge    = "sha256:" + strings.Repeat("2", 64)
	// stubSizes are the sizes the descriptors give; every other blob says 1.
	stubSizes = map[string]int64{stubTiny: 67, stubHuge: 3 << 30}
)

func digestOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

type stubOptions struct {
	user, password                    string
	fillAfter                         time.Duration
	absent, stale, indexed, childless map[string]bool
	noConfig, noLayer                 map[string]bool
	noArm, noArmLayer                 map[string]bool // the arm64 child, or its own layer, is absent
	remembers, noPush                 map[string]bool
	remembersConfig, forgets          map[string]bool
	// noLogin: the pull-through project refuses a read with a login, as a
	// registry does for a robot that was given other projects only.
	noLogin bool
	// holdGet: a GET of a GET-only blob is answered only once that blob was
	// asked for by HEAD this many times (at most 20 s; 0 answers at once).
	// Two images that share the blob then both find it missing before it is
	// stored, whichever of them runs first: the order is set, not timed.
	holdGet int
}

type stub struct {
	opt     stubOptions
	mu      sync.Mutex
	first   map[string]time.Time
	fetched map[string]bool          // <repo>@<digest> of a GET-only blob fetched by GET, or of an uploaded one
	heads   map[string]int           // HEADs of a GET-only blob, by <repo>@<digest>
	enough  map[string]chan struct{} // closed once heads reaches opt.holdGet
	hits    int                      // every request but the /v2/ ping
	log     []string                 // "<method> <path>" of every authorized request
}

func newStub(opt stubOptions) *stub {
	if opt.absent == nil {
		opt.absent = map[string]bool{}
	}
	if opt.stale == nil {
		opt.stale = map[string]bool{}
	}
	if opt.indexed == nil {
		opt.indexed = map[string]bool{}
	}
	if opt.childless == nil {
		opt.childless = map[string]bool{}
	}
	return &stub{opt: opt, first: map[string]time.Time{}, fetched: map[string]bool{}, heads: map[string]int{}, enough: map[string]chan struct{}{}}
}

// record returns how many requests the stand-in had (the /v2/ ping aside) and
// the authorized ones, method and path.
func (s *stub) record() (int, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits, append([]string(nil), s.log...)
}

// getOnly says whether a blob of repo answers HEAD with 404 until it was
// fetched by GET once.
func getOnly(repo, digest string) bool {
	return (strings.HasSuffix(repo, "getfill/app") || strings.HasSuffix(repo, "bigfill/app")) &&
		(digest == stubTiny || digest == stubHuge)
}

// enoughHeads is the channel closed once the GET-only blob key was asked for
// by HEAD opt.holdGet times. The caller holds s.mu.
func (s *stub) enoughHeads(key string) chan struct{} {
	ch, ok := s.enough[key]
	if !ok {
		ch = make(chan struct{})
		s.enough[key] = ch
	}
	return ch
}

func stubIndex(child, arm string) []byte {
	b, _ := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json",
		"manifests": []map[string]any{
			{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": child, "size": 1,
				"platform": map[string]string{"os": "linux", "architecture": "amd64"}},
			{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": arm, "size": 1,
				"platform": map[string]string{"os": "linux", "architecture": "arm64"}},
			{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:" + strings.Repeat("e", 64), "size": 1,
				"platform": map[string]string{"os": "unknown", "architecture": "unknown"}},
		},
	})
	return b
}

func stubManifest(note string, layers ...string) []byte {
	ls := []map[string]any{}
	for _, l := range layers {
		size, ok := stubSizes[l]
		if !ok {
			size = 1
		}
		ls = append(ls, map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": l, "size": size})
	}
	b, _ := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config":      map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": stubConfig, "size": 1},
		"layers":      ls,
		"annotations": map[string]string{"stub": note},
	})
	return b
}

func (s *stub) send(w http.ResponseWriter, code int, ctype string, body []byte) {
	w.Header().Set("Content-Type", ctype)
	if code == http.StatusOK && (strings.Contains(ctype, "manifest") || strings.Contains(ctype, "index")) {
		sum := sha256.Sum256(body)
		w.Header().Set("Docker-Content-Digest", "sha256:"+hex.EncodeToString(sum[:]))
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func (s *stub) unknown(w http.ResponseWriter, code string) {
	s.send(w, http.StatusNotFound, "application/json", []byte(`{"errors":[{"code":"`+code+`"}]}`))
}

func (s *stub) authorized(r *http.Request) bool {
	if s.opt.noLogin && strings.HasPrefix(r.URL.Path, "/v2/"+throughPath) {
		return r.Header.Get("Authorization") == "Bearer stub-anonymous"
	}
	return r.Header.Get("Authorization") == "Bearer stub-token"
}

func (s *stub) token(w http.ResponseWriter, r *http.Request) {
	if s.opt.noLogin && r.Header.Get("Authorization") == "" {
		s.send(w, http.StatusOK, "application/json", []byte(`{"token":"stub-anonymous"}`))
		return
	}
	if s.opt.user != "" {
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(s.opt.user+":"+s.opt.password))
		if r.Header.Get("Authorization") != want {
			s.send(w, http.StatusUnauthorized, "application/json", []byte(`{"errors":[{"code":"UNAUTHORIZED"}]}`))
			return
		}
	}
	s.send(w, http.StatusOK, "application/json", []byte(`{"token":"stub-token"}`))
}

func (s *stub) filled(repo string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.first[repo]
	return ok && time.Since(t) >= s.opt.fillAfter
}

func (s *stub) asked(repo string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.first[repo]; !ok {
		s.first[repo] = time.Now()
	}
}

func (s *stub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p != "/v2/" && p != "/v2" {
		s.mu.Lock()
		s.hits++
		s.mu.Unlock()
	}
	switch {
	case p == "/token":
		s.token(w, r)
		return
	case p == "/v2/" || p == "/v2":
		s.send(w, http.StatusOK, "application/json", []byte("{}"))
		return
	case !strings.HasPrefix(p, "/v2/"):
		s.unknown(w, "NOT_FOUND")
		return
	}
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="http://%s/token",service="stub",scope="repository:x:pull"`, r.Host))
		s.send(w, http.StatusUnauthorized, "application/json", []byte(`{"errors":[{"code":"UNAUTHORIZED"}]}`))
		return
	}
	s.mu.Lock()
	s.log = append(s.log, r.Method+" "+p)
	s.mu.Unlock()
	parts := strings.Split(strings.TrimPrefix(p, "/v2/"), "/")
	if len(parts) < 3 {
		s.unknown(w, "NAME_UNKNOWN")
		return
	}
	kind, ref := parts[len(parts)-2], parts[len(parts)-1]
	repo := strings.Join(parts[:len(parts)-2], "/")
	if strings.HasSuffix(repo, "redirected/app") {
		http.Redirect(w, r, fmt.Sprintf("/v2/%s/%s/%s", strings.TrimSuffix(repo, "redirected/app")+"healthy/app", kind, ref), http.StatusMovedPermanently)
		return
	}
	switch kind {
	case "manifests":
		s.manifest(w, repo, ref)
	case "blobs":
		s.blob(w, r, repo, ref)
	case "uploads":
		s.upload(w, r, strings.TrimSuffix(repo, "/blobs"))
	default:
		s.unknown(w, "NAME_UNKNOWN")
	}
}

func (s *stub) manifest(w http.ResponseWriter, repo, ref string) {
	const index, single = "application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json"
	if name, ok := published(repo); ok {
		repo = name
		note := repo
		if s.opt.stale[repo] {
			note += " (stale)"
		}
		image := stubManifest(note, stubLayer1)
		digest := digestOf(string(image))
		half := stubManifest(note+" arm64", stubLayer1, stubArm)
		arm := digestOf(string(half))
		switch {
		case s.opt.absent[repo]:
			s.unknown(w, "MANIFEST_UNKNOWN")
		case ref == arm && s.opt.indexed[repo] && !s.opt.noArm[repo]:
			s.send(w, http.StatusOK, single, half)
		case strings.HasPrefix(ref, "sha256:") && (ref != digest || s.opt.childless[repo]):
			s.unknown(w, "MANIFEST_UNKNOWN")
		case !strings.HasPrefix(ref, "sha256:") && (s.opt.indexed[repo] || s.opt.childless[repo]):
			s.send(w, http.StatusOK, index, stubIndex(digest, arm))
		default:
			s.send(w, http.StatusOK, single, image)
		}
		return
	}
	s.asked(repo)
	indexed := false
	for _, k := range []string{"healthy/app", "damaged/app", "filling/app", "neverfill/app", "slowfill/app", "neveranswer/app"} {
		indexed = indexed || strings.HasSuffix(repo, k)
	}
	switch {
	case strings.HasSuffix(repo, "single/app"):
		s.send(w, http.StatusOK, single, stubManifest(repo, stubLayer1))
	case strings.HasSuffix(repo, "getfill/app"):
		s.send(w, http.StatusOK, single, stubManifest(repo, stubLayer1, stubTiny))
	case strings.HasSuffix(repo, "bigfill/app"):
		s.send(w, http.StatusOK, single, stubManifest(repo, stubTiny, stubHuge))
	case !indexed:
		s.unknown(w, "MANIFEST_UNKNOWN")
	case !strings.HasPrefix(ref, "sha256:") && strings.HasSuffix(repo, "damaged/app"):
		s.send(w, http.StatusOK, index, stubIndex(brokenChild, unknownArm))
	case !strings.HasPrefix(ref, "sha256:"):
		s.send(w, http.StatusOK, index, stubIndex(okChild, unknownArm))
	case ref == okChild:
		s.send(w, http.StatusOK, single, stubManifest("child", stubLayer1, stubLayer2))
	default:
		s.unknown(w, "MANIFEST_UNKNOWN") // the damaged cache entry
	}
}

// upload is a push of one blob in the two requests of the distribution API: a
// POST that names where, and a PUT of the whole content with its digest.
func (s *stub) upload(w http.ResponseWriter, r *http.Request, repo string) {
	if name, _ := published(repo); s.opt.noPush[name] {
		s.send(w, http.StatusForbidden, "application/json", []byte(`{"errors":[{"code":"DENIED"}]}`))
		return
	}
	switch r.Method {
	case http.MethodPost:
		w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/?_state=1")
		s.send(w, http.StatusAccepted, "application/json", nil)
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		digest := r.URL.Query().Get("digest")
		if err != nil || r.URL.Query().Get("_state") != "1" || digestOf(string(body)) != digest {
			s.send(w, http.StatusBadRequest, "application/json", []byte(`{"errors":[{"code":"DIGEST_INVALID"}]}`))
			return
		}
		s.mu.Lock()
		s.fetched[repo+"@"+digest] = true
		s.mu.Unlock()
		s.send(w, http.StatusCreated, "application/json", nil)
	default:
		s.unknown(w, "BLOB_UPLOAD_UNKNOWN")
	}
}

// stored says whether a blob was uploaded, or fetched by GET, since the start.
func (s *stub) stored(repo, digest string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fetched[repo+"@"+digest]
}

func (s *stub) blob(w http.ResponseWriter, r *http.Request, repo, digest string) {
	method := r.Method
	if getOnly(repo, digest) {
		// The origin fetches a proxied blob it lacks when, and only when, it is
		// asked for it by GET; a HEAD of it answers 404 until then.
		key := repo + "@" + digest
		if method == http.MethodGet && s.opt.holdGet > 0 {
			s.mu.Lock()
			enough := s.enoughHeads(key)
			s.mu.Unlock()
			select {
			case <-enough:
			case <-time.After(20 * time.Second):
			}
		}
		s.mu.Lock()
		if method == http.MethodGet {
			s.fetched[key] = true
		}
		stored := s.fetched[key]
		if method == http.MethodHead {
			// Counted with the answer decided: the HEAD that releases a held
			// GET is still answered as before that GET.
			s.heads[key]++
			if s.heads[key] == s.opt.holdGet {
				close(s.enoughHeads(key))
			}
		}
		s.mu.Unlock()
		if !stored {
			s.unknown(w, "BLOB_UNKNOWN")
			return
		}
		s.send(w, http.StatusOK, "application/octet-stream", []byte(strings.Repeat("x", int(stubSizes[stubTiny]))))
		return
	}
	present := digest == stubConfig || digest == stubLayer1 || digest == stubLayer2 || digest == stubArm
	name, first := published(repo)
	switch {
	case first && s.opt.absent[name]:
		present = false
	case first && s.opt.noArmLayer[name] && digest == stubArm:
		present = s.stored(repo, digest)
	case first && s.opt.noConfig[name] && digest == stubConfig:
		present = s.stored(repo, digest)
	case first && s.opt.forgets[name] && digest == stubLayer1:
		present = method == http.MethodHead || s.stored(repo, digest)
	case first && (s.opt.remembers[name] && digest == stubLayer1 || s.opt.remembersConfig[name] && digest == stubConfig):
		if method == http.MethodGet && !s.stored(repo, digest) {
			endsShort(w, nil)
			return
		}
	case first && s.opt.noLayer[name] && digest == stubLayer1:
		s.mu.Lock()
		if method == http.MethodGet && name != repo {
			s.fetched[repo+"@"+digest] = true
		}
		present = s.fetched[repo+"@"+digest]
		s.mu.Unlock()
	case digest == stubConfig:
	case strings.HasSuffix(repo, "neverfill/app"):
		present = false
	case strings.HasSuffix(repo, "filling/app"):
		present = present && s.filled(repo)
	case digest == stubLayer1 && strings.HasSuffix(repo, "neveranswer/app"):
		<-r.Context().Done()
		return
	case digest == stubLayer1 && strings.HasSuffix(repo, "slowfill/app"):
		key := repo + "@" + digest
		s.mu.Lock()
		stored := s.fetched[key]
		s.mu.Unlock()
		if !stored {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(s.opt.fillAfter):
			}
			s.mu.Lock()
			s.fetched[key] = true
			s.mu.Unlock()
		}
	}
	if !present {
		s.unknown(w, "BLOB_UNKNOWN")
		return
	}
	body := "{}"
	switch digest {
	case stubLayer1:
		body = "layer"
	case stubArm:
		body = "arm64 layer"
	}
	s.send(w, http.StatusOK, "application/octet-stream", []byte(body))
}

// endsShort answers 200 with a Content-Length and no content: the server then
// closes the connection.
func endsShort(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Length", "5")
	w.WriteHeader(http.StatusOK)
}

func commaSet(v string) map[string]bool {
	m := map[string]bool{}
	for _, x := range strings.Split(v, ",") {
		if x = strings.TrimSpace(x); x != "" {
			m[x] = true
		}
	}
	return m
}

func runStub(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("stub", flag.ContinueOnError)
	fs.SetOutput(stderr)
	portFile := fs.String("port-file", "", "the file the port is written to once the stand-in listens")
	user := fs.String("user", "", "the Basic login /token requires (none: any)")
	password := fs.String("password", "", "its password")
	fillAfter := fs.Duration("fill-after", 2*time.Second, "how long */filling/app takes to fill its layers")
	absent := fs.String("absent", "", "first-party repositories (openova-io/openova/<name>) this registry lacks, comma separated")
	stale := fs.String("stale", "", "first-party repositories this registry holds with another digest, comma separated")
	indexed := fs.String("indexed", "", "first-party repositories served as an index over their linux/amd64 image (as ghcr publishes them), comma separated")
	childless := fs.String("childless", "", "first-party repositories whose index is served while its linux/amd64 child is unknown, comma separated")
	noConfig := fs.String("no-config", "", "first-party repositories whose manifest is served while its config is absent, comma separated")
	noLayer := fs.String("no-layer", "", "first-party repositories whose manifest is served while its layer is absent, comma separated")
	remembers := fs.String("remembers", "", "first-party repositories whose layer answers HEAD while its GET answers 200 and ends without content, until it is uploaded, comma separated")
	remembersConfig := fs.String("remembers-config", "", "the same for the config, comma separated")
	forgets := fs.String("forgets", "", "first-party repositories whose layer answers HEAD while its GET answers 404, until it is uploaded, comma separated")
	noPush := fs.String("no-push", "", "first-party repositories that refuse an upload, comma separated")
	if fs.Parse(args) != nil || *portFile == "" {
		return 2
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		sayln(stderr, err)
		return 2
	}
	port := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
	if err := os.WriteFile(*portFile+".tmp", []byte(port), 0o600); err != nil {
		sayln(stderr, err)
		return 2
	}
	if err := os.Rename(*portFile+".tmp", *portFile); err != nil {
		sayln(stderr, err)
		return 2
	}
	srv := &http.Server{Handler: newStub(stubOptions{user: *user, password: *password, fillAfter: *fillAfter,
		absent: commaSet(*absent), stale: commaSet(*stale), indexed: commaSet(*indexed), childless: commaSet(*childless),
		noConfig: commaSet(*noConfig), noLayer: commaSet(*noLayer), remembers: commaSet(*remembers), noPush: commaSet(*noPush),
		remembersConfig: commaSet(*remembersConfig), forgets: commaSet(*forgets)}),
		ReadHeaderTimeout: 10 * time.Second}
	if err := srv.Serve(ln); err != nil {
		sayln(stderr, err)
		return 2
	}
	return 0
}
