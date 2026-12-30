// Command handover-stub is the parent's API in the hand-over scenario (SOV-212,
// tests/hermetic/handover): the two routes of the parent that a hand-over ends with, over a
// folder that stands for the parent's stores.
//
//	POST <base>/api/v1/handover/finalise/{id}   the child releases its parent
//	GET  <base>/api/v1/deployments/{id}/custody  what the parent still holds of the child
//
// The store folder holds, per deployment, what a parent keeps of a child it provisioned:
//
//	owner-session.sha256                       SHA-256 (hex) of the owner session the custody route asks for
//	deployments/<id>/record.json               the deployment record (a full record holds the field request)
//	deployments/<id>/tofu/                     the OpenTofu workdir (holds.tofuWorkdir)
//	deployments/<id>/tofu/terraform.tfstate    the state file (holds.stateFile)
//	deployments/<id>/tofu/tofu.auto.tfvars.json the variables file (holds.variablesFile)
//	deployments/<id>/kubeconfigs/*             one per region (holds.kubeconfigs)
//	deployments/<id>/peer-tokens/*             one per region (holds.peerTokens)
//	deployments/<id>/cloud-credential          the child's cloud credential (holds.cloudCredential)
//	deployments/<id>/release-token.sha256      SHA-256 (hex) of the release token (holds.releaseToken)
//	deployments/<id>/loops/*                   the parent's standing loops for the child (holds.standingLoops)
//
// The custody report is computed by scanning these paths on every request, never from a flag.
// It refuses what the parent refuses:
//
//	custody   401 without the owner session (cookie catalyst_session); 404 for an unknown id
//	finalise  401 when the bearer token is not the release token of that id (an unknown id, an
//	          absent or wrong token, or one already used); 409 when the child is not handed over,
//	          or a flag of the body is not true; 400 for a body that is not
//	          {"stateSerial":int>=0,"stateLineage":"<uuid>","bootstrapAccessRevoked":bool,
//	          "cloudCredentialRevoked":bool}; 500, with the report, when a hold is left after the
//	          purge (the release token is then kept, so the call can be made again)
//
// A finalise that passes purges every hold, then the release token (valid once), and leaves the
// record as a tombstone with state released; it answers 200 with the custody report.
//
//	handover-stub serve -store <dir> -addr <host:port> [-base /sovereign] [-cert <pem> -key <pem>]
//	handover-stub seed -store <dir> -id <id> -fqdn <fqdn> [-state handed-over] [-regions 2] -token-out <file> -session-out <file>
//	handover-stub api-probe -url <API URL> -ca <pem> -id <id> -session-file <file> -token-file <file>
//	handover-stub s3-probe -url <S3 URL> -access <key> -secret-file <file> -bucket <name>
//	handover-stub parent-key -key-out <pem> -jwk-out <file>
//	handover-stub parent-token -key-file <pem> -fqdn <fqdn> -purpose <purpose> -header-out <file>
//
// seed writes a deployment that holds everything (one kubeconfig and one peer token per region),
// a release token and an owner session (each 32 random bytes, hex), stored hashed; the plain
// values go to -token-out and -session-out. serve logs one line per request. api-probe passes
// when the API at the URL refuses what the parent refuses and holds the child (apiProbe; it
// releases nothing). s3-probe passes when the S3 store at the URL creates the bucket for a
// request signed with its key (AWS Signature Version 4) and refuses one signed with another
// secret and one not signed (s3Probe). parent-key writes the parent's hand-over key pair, the
// public half as the JWK a new Sovereign is given. parent-token signs a token for one Sovereign
// and one hand-over route and writes the request header that carries it, never to the output. Exit codes: 0 done or passed; 1 the server stopped, a seed
// could not be written or a probe failed (the error names each answer); 2 wrong usage.
package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	stateHeld       = "held"
	stateHandedOver = "handed-over"
	stateReleased   = "released"
	sessionCookie   = "catalyst_session"
)

var (
	idPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
	uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// removeAll removes one hold; a test replaces it to leave a hold behind.
	removeAll = os.RemoveAll
	now       = func() time.Time { return time.Now().UTC() }
)

// record is deployments/<id>/record.json. Request is the deployment's request: a full record
// holds it, a tombstone does not.
type record struct {
	DeploymentID        string          `json:"deploymentId"`
	SovereignFQDN       string          `json:"sovereignFQDN"`
	State               string          `json:"state"`
	CloudAccount        string          `json:"cloudAccount"`
	HandoverCompletedAt string          `json:"handoverCompletedAt,omitempty"`
	ReleasedAt          string          `json:"releasedAt,omitempty"`
	StateSerial         *int64          `json:"stateSerial,omitempty"`
	StateLineage        string          `json:"stateLineage,omitempty"`
	Request             json.RawMessage `json:"request,omitempty"`
}

type holds struct {
	TofuWorkdir      bool   `json:"tofuWorkdir"`
	StateFile        bool   `json:"stateFile"`
	VariablesFile    bool   `json:"variablesFile"`
	Kubeconfigs      int    `json:"kubeconfigs"`
	PeerTokens       int    `json:"peerTokens"`
	CloudCredential  bool   `json:"cloudCredential"`
	ReleaseToken     bool   `json:"releaseToken"`
	StandingLoops    int    `json:"standingLoops"`
	DeploymentRecord string `json:"deploymentRecord"`
}

// report is the custody report.
type report struct {
	DeploymentID        string `json:"deploymentId"`
	SovereignFQDN       string `json:"sovereignFQDN"`
	State               string `json:"state"`
	Holds               holds  `json:"holds"`
	CloudAccount        string `json:"cloudAccount"`
	HandoverCompletedAt string `json:"handoverCompletedAt,omitempty"`
	ReleasedAt          string `json:"releasedAt,omitempty"`
	GeneratedAt         string `json:"generatedAt"`
}

// finaliseBody is the body of the finalise route; a field that is absent stays nil.
type finaliseBody struct {
	StateSerial            *int64  `json:"stateSerial"`
	StateLineage           *string `json:"stateLineage"`
	BootstrapAccessRevoked *bool   `json:"bootstrapAccessRevoked"`
	CloudCredentialRevoked *bool   `json:"cloudCredentialRevoked"`
}

type stub struct{ store string }

func (s stub) depDir(id string) string { return filepath.Join(s.store, "deployments", id) }

// known reports whether id is a deployment of the store.
func (s stub) known(id string) bool {
	if !idPattern.MatchString(id) {
		return false
	}
	_, err := os.Stat(filepath.Join(s.depDir(id), "record.json"))
	return err == nil
}

func readRecord(dir string) (record, error) {
	var r record
	b, err := fs.ReadFile(os.DirFS(dir), "record.json")
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r)
}

func writeRecord(dir string, r record) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "record.json"), append(b, '\n'), 0o600)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// count is the number of entries of a folder; 0 when it is absent.
func count(p string) int {
	e, err := os.ReadDir(p)
	if err != nil {
		return 0
	}
	return len(e)
}

// scan computes the custody report of a deployment from its paths.
func scan(dir string) (report, error) {
	r, err := readRecord(dir)
	if err != nil {
		return report{}, err
	}
	h := holds{
		TofuWorkdir:      exists(filepath.Join(dir, "tofu")),
		StateFile:        exists(filepath.Join(dir, "tofu", "terraform.tfstate")),
		VariablesFile:    exists(filepath.Join(dir, "tofu", "tofu.auto.tfvars.json")),
		Kubeconfigs:      count(filepath.Join(dir, "kubeconfigs")),
		PeerTokens:       count(filepath.Join(dir, "peer-tokens")),
		CloudCredential:  exists(filepath.Join(dir, "cloud-credential")),
		ReleaseToken:     exists(filepath.Join(dir, "release-token.sha256")),
		StandingLoops:    count(filepath.Join(dir, "loops")),
		DeploymentRecord: "tombstone",
	}
	if len(r.Request) > 0 {
		h.DeploymentRecord = "full"
	}
	return report{DeploymentID: r.DeploymentID, SovereignFQDN: r.SovereignFQDN, State: r.State, Holds: h,
		CloudAccount: r.CloudAccount, HandoverCompletedAt: r.HandoverCompletedAt, ReleasedAt: r.ReleasedAt,
		GeneratedAt: now().Format(time.RFC3339)}, nil
}

// heldBesidesToken reports whether a hold other than the release token and the record is left.
func (h holds) heldBesidesToken() bool {
	return h.TofuWorkdir || h.StateFile || h.VariablesFile || h.Kubeconfigs > 0 || h.PeerTokens > 0 ||
		h.CloudCredential || h.StandingLoops > 0
}

// holdsEverything reports whether every hold is present: the workdir with its state and variables
// files, a kubeconfig, a peer token, the cloud credential, a standing loop, the release token and
// the full record.
func (h holds) holdsEverything() bool {
	return h.TofuWorkdir && h.StateFile && h.VariablesFile && h.Kubeconfigs > 0 && h.PeerTokens > 0 &&
		h.CloudCredential && h.StandingLoops > 0 && h.ReleaseToken && h.DeploymentRecord == "full"
}

func digest(v string) string { s := sha256.Sum256([]byte(v)); return hex.EncodeToString(s[:]) }

// matches reports whether value hashes to the hex SHA-256 held in the file name of folder dir.
func matches(dir, name, value string) bool {
	if value == "" {
		return false
	}
	b, err := fs.ReadFile(os.DirFS(dir), name)
	if err != nil {
		return false
	}
	want := strings.TrimSpace(string(b))
	return len(want) == 64 && subtle.ConstantTimeCompare([]byte(want), []byte(digest(value))) == 1
}

func reply(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, code int, kind, detail string) {
	reply(w, code, map[string]string{"error": kind, "detail": detail})
}

func (s stub) custody(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || !matches(s.store, "owner-session.sha256", c.Value) {
		refuse(w, http.StatusUnauthorized, "no-session", "the custody route needs the owner session")
		return
	}
	id := r.PathValue("id")
	if !s.known(id) {
		refuse(w, http.StatusNotFound, "unknown-deployment", id)
		return
	}
	rep, err := scan(s.depDir(id))
	if err != nil {
		refuse(w, http.StatusInternalServerError, "store", err.Error())
		return
	}
	reply(w, http.StatusOK, rep)
}

// decodeBody reads the finalise body: every field present, stateSerial >= 0, stateLineage a UUID.
func decodeBody(r io.Reader) (finaliseBody, error) {
	var b finaliseBody
	d := json.NewDecoder(io.LimitReader(r, 1<<16))
	d.DisallowUnknownFields()
	if err := d.Decode(&b); err != nil {
		return b, err
	}
	switch {
	case b.StateSerial == nil || *b.StateSerial < 0:
		return b, errors.New("stateSerial must be an integer of 0 or more")
	case b.StateLineage == nil || !uuidPattern.MatchString(*b.StateLineage):
		return b, errors.New("stateLineage must be a UUID")
	case b.BootstrapAccessRevoked == nil || b.CloudCredentialRevoked == nil:
		return b, errors.New("bootstrapAccessRevoked and cloudCredentialRevoked are required")
	}
	return b, nil
}

func (s stub) finalise(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !s.known(id) || !matches(s.depDir(id), "release-token.sha256", tok) {
		refuse(w, http.StatusUnauthorized, "bad-token", "not the release token of this deployment")
		return
	}
	dir := s.depDir(id)
	rec, err := readRecord(dir)
	if err != nil {
		refuse(w, http.StatusInternalServerError, "store", err.Error())
		return
	}
	if rec.State != stateHandedOver {
		refuse(w, http.StatusConflict, "not-handed-over", "the child is "+rec.State)
		return
	}
	body, err := decodeBody(r.Body)
	if err != nil {
		refuse(w, http.StatusBadRequest, "bad-body", err.Error())
		return
	}
	if !*body.BootstrapAccessRevoked {
		refuse(w, http.StatusConflict, "flag-not-true", "bootstrapAccessRevoked")
		return
	}
	if !*body.CloudCredentialRevoked {
		refuse(w, http.StatusConflict, "flag-not-true", "cloudCredentialRevoked")
		return
	}
	for _, p := range []string{"tofu", "kubeconfigs", "peer-tokens", "cloud-credential", "loops"} {
		if err := removeAll(filepath.Join(dir, p)); err != nil {
			log.Printf("finalise %s: %s not removed: %v", id, p, err)
		}
	}
	rep, err := scan(dir)
	if err != nil || rep.Holds.heldBesidesToken() {
		reply(w, http.StatusInternalServerError, rep)
		return
	}
	tomb := record{DeploymentID: rec.DeploymentID, SovereignFQDN: rec.SovereignFQDN, State: stateReleased,
		CloudAccount: rec.CloudAccount, HandoverCompletedAt: rec.HandoverCompletedAt,
		ReleasedAt: now().Format(time.RFC3339), StateSerial: body.StateSerial, StateLineage: *body.StateLineage}
	if err := removeAll(filepath.Join(dir, "release-token.sha256")); err != nil {
		log.Printf("finalise %s: release token not removed: %v", id, err)
	}
	if err := writeRecord(dir, tomb); err != nil {
		log.Printf("finalise %s: record not written: %v", id, err)
	}
	rep, err = scan(dir)
	if err != nil || rep.Holds.ReleaseToken || rep.Holds.DeploymentRecord != "tombstone" || rep.State != stateReleased {
		reply(w, http.StatusInternalServerError, rep)
		return
	}
	reply(w, http.StatusOK, rep)
}

// logged writes one line per request: method, path, status.
func logged(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &status{ResponseWriter: w, code: http.StatusOK}
		h.ServeHTTP(sw, r)
		log.Printf("%s %s %d", r.Method, r.URL.Path, sw.code)
	})
}

type status struct {
	http.ResponseWriter
	code int
}

func (s *status) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }

// handler serves the two routes under base ("" or a path such as /sovereign).
func handler(store, base string) http.Handler {
	s := stub{store: store}
	base = strings.TrimSuffix(base, "/")
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+base+"/api/v1/handover/finalise/{id}", s.finalise)
	mux.HandleFunc("GET "+base+"/api/v1/deployments/{id}/custody", s.custody)
	return logged(mux)
}

// randomHex is n random bytes, hex.
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func writeFile(p, text string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(text), 0o600)
}

// seed writes a deployment that holds everything, its release token and the owner session.
func seed(store, id, fqdn, state string, regions int, tokenOut, sessionOut string) error {
	switch {
	case !idPattern.MatchString(id):
		return fmt.Errorf("the id %q is not a deployment id", id)
	case fqdn == "" || tokenOut == "" || sessionOut == "":
		return errors.New("-fqdn, -token-out and -session-out are required")
	case state != stateHeld && state != stateHandedOver:
		return fmt.Errorf("a seeded deployment is %s or %s, not %q", stateHeld, stateHandedOver, state)
	case regions < 1:
		return errors.New("-regions must be 1 or more")
	}
	dir := stub{store: store}.depDir(id)
	if exists(dir) {
		return fmt.Errorf("the deployment %s is in the store already", id)
	}
	tok, err := randomHex(32)
	if err != nil {
		return err
	}
	ses, err := randomHex(32)
	if err != nil {
		return err
	}
	files := map[string]string{
		"tofu/terraform.tfstate":      "{\"version\": 4, \"serial\": 1}\n",
		"tofu/tofu.auto.tfvars.json":  "{\"sovereign_fqdn\": \"" + fqdn + "\"}\n",
		"cloud-credential":            "fixture cloud credential of " + id + "\n",
		"release-token.sha256":        digest(tok) + "\n",
		"loops/handover-status-watch": "the parent's watch of " + id + "\n",
	}
	for i := 1; i <= regions; i++ {
		files[fmt.Sprintf("kubeconfigs/region-%d.yaml", i)] = "fixture kubeconfig\n"
		files[fmt.Sprintf("peer-tokens/region-%d", i)] = "fixture peer token\n"
	}
	for p, text := range files {
		if err := writeFile(filepath.Join(dir, p), text); err != nil {
			return err
		}
	}
	rec := record{DeploymentID: id, SovereignFQDN: fqdn, State: state, CloudAccount: "parent-administered",
		Request: json.RawMessage(fmt.Sprintf(`{"sovereignFQDN":%q,"regions":%d}`, fqdn, regions))}
	if state == stateHandedOver {
		rec.HandoverCompletedAt = now().Format(time.RFC3339)
	}
	if err := writeRecord(dir, rec); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(store, "owner-session.sha256"), digest(ses)+"\n"); err != nil {
		return err
	}
	if err := writeFile(tokenOut, tok+"\n"); err != nil {
		return err
	}
	return writeFile(sessionOut, ses+"\n")
}

// hmacOf is HMAC-SHA256 of text under key.
func hmacOf(key []byte, text string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(text))
	return m.Sum(nil)
}

// signV4 signs a request of an empty body for S3 with AWS Signature Version 4 in region
// us-east-1, over the headers host, x-amz-content-sha256 and x-amz-date. The query of the URL
// must already be in canonical order.
func signV4(req *http.Request, access, secret string, at time.Time) {
	const region, service, signed = "us-east-1", "s3", "host;x-amz-content-sha256;x-amz-date"
	date, stamp, payload := at.Format("20060102"), at.Format("20060102T150405Z"), digest("")
	req.Header.Set("x-amz-date", stamp)
	req.Header.Set("x-amz-content-sha256", payload)
	canonical := strings.Join([]string{req.Method, req.URL.EscapedPath(), req.URL.RawQuery,
		"host:" + req.URL.Host + "\nx-amz-content-sha256:" + payload + "\nx-amz-date:" + stamp + "\n", signed, payload}, "\n")
	scope := date + "/" + region + "/" + service + "/aws4_request"
	key := []byte("AWS4" + secret)
	for _, p := range []string{date, region, service, "aws4_request"} {
		key = hmacOf(key, p)
	}
	sig := hex.EncodeToString(hmacOf(key, "AWS4-HMAC-SHA256\n"+stamp+"\n"+scope+"\n"+digest(canonical)))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+access+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

// s3Probe checks that the S3 store at base takes a request signed with its key and refuses one
// signed with another secret and one not signed: it creates the bucket (200), lists it signed
// (200), signed with another secret (403) and not signed (403). The error names every answer
// that is not the one wanted.
func s3Probe(c *http.Client, base, access, secret, bucket string) error {
	var bad []string
	for _, s := range []struct {
		what, method, secret string
		want                 int
	}{
		{"create the bucket signed with its key", http.MethodPut, secret, http.StatusOK},
		{"list it signed with its key", http.MethodGet, secret, http.StatusOK},
		{"list it signed with another secret", http.MethodGet, "not-" + secret, http.StatusForbidden},
		{"list it not signed", http.MethodGet, "", http.StatusForbidden},
	} {
		req, err := http.NewRequest(s.method, strings.TrimSuffix(base, "/")+"/"+bucket, nil)
		if err != nil {
			return err
		}
		if s.secret != "" {
			signV4(req, access, s.secret, now())
		}
		resp, err := c.Do(req)
		if err != nil {
			bad = append(bad, s.what+": "+err.Error())
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode != s.want {
			bad = append(bad, fmt.Sprintf("%s: %d, want %d", s.what, resp.StatusCode, s.want))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the S3 store at %s: %s", base, strings.Join(bad, "; "))
	}
	return nil
}

// apiProbe checks that the parent's API at base (TLS through the client c) refuses what the
// parent refuses and holds the child id: custody without the owner session 401, of another id
// 404, with the session 200 with state handed-over and every hold present; finalise with another
// token 401, and with the release token but bootstrapAccessRevoked false 409. It releases
// nothing. The error names every answer that is not the one wanted.
func apiProbe(c *http.Client, base, id, session, token string) error {
	base = strings.TrimSuffix(base, "/")
	custody, finalise := "/api/v1/deployments/"+id+"/custody", "/api/v1/handover/finalise/"+id
	flagFalse := `{"stateSerial":1,"stateLineage":"00000000-0000-4000-8000-000000000000","bootstrapAccessRevoked":false,"cloudCredentialRevoked":true}`
	valid := strings.Replace(flagFalse, `"bootstrapAccessRevoked":false`, `"bootstrapAccessRevoked":true`, 1)
	var bad []string
	for _, s := range []struct {
		what, method, path, session, token, body string
		want                                     int
	}{
		{"custody without the owner session", http.MethodGet, custody, "", "", "", http.StatusUnauthorized},
		{"custody of another id", http.MethodGet, "/api/v1/deployments/x" + id + "/custody", session, "", "", http.StatusNotFound},
		{"custody of the child", http.MethodGet, custody, session, "", "", http.StatusOK},
		{"finalise with another token", http.MethodPost, finalise, "", "not-" + token, valid, http.StatusUnauthorized},
		{"finalise with a flag false", http.MethodPost, finalise, "", token, flagFalse, http.StatusConflict},
	} {
		req, err := http.NewRequest(s.method, base+s.path, strings.NewReader(s.body))
		if err != nil {
			return err
		}
		if s.session != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: s.session})
		}
		if s.token != "" {
			req.Header.Set("Authorization", "Bearer "+s.token)
		}
		resp, err := c.Do(req)
		if err != nil {
			bad = append(bad, s.what+": "+err.Error())
			continue
		}
		var rep report
		derr := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&rep)
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode != s.want:
			bad = append(bad, fmt.Sprintf("%s: %d, want %d", s.what, resp.StatusCode, s.want))
		case s.want == http.StatusOK && (derr != nil || rep.DeploymentID != id || rep.State != stateHandedOver || !rep.Holds.holdsEverything()):
			bad = append(bad, fmt.Sprintf("%s: the report is %+v, want the child %s handed over, holding everything", s.what, rep, id))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the parent's API at %s: %s", base, strings.Join(bad, "; "))
	}
	return nil
}

func usage() int {
	fmt.Fprintln(os.Stderr, "usage: handover-stub serve -store <dir> -addr <host:port> [-base /sovereign] [-cert <pem> -key <pem>]")
	fmt.Fprintln(os.Stderr, "       handover-stub seed -store <dir> -id <id> -fqdn <fqdn> [-state handed-over] [-regions 2] -token-out <file> -session-out <file>")
	fmt.Fprintln(os.Stderr, "       handover-stub s3-probe -url <S3 URL> -access <key> -secret-file <file> -bucket <name>")
	fmt.Fprintln(os.Stderr, "       handover-stub api-probe -url <API URL> -ca <pem> -id <id> -session-file <file> -token-file <file>")
	fmt.Fprintln(os.Stderr, "       handover-stub parent-key -key-out <pem> -jwk-out <file>")
	fmt.Fprintln(os.Stderr, "       handover-stub parent-token -key-file <pem> -fqdn <fqdn> -purpose <purpose> -header-out <file>")
	return 2
}

func run(args []string) int {
	if len(args) == 0 {
		return usage()
	}
	fset := flag.NewFlagSet(args[0], flag.ContinueOnError)
	store := fset.String("store", "", "the folder that stands for the parent's stores")
	switch args[0] {
	case "serve":
		addr := fset.String("addr", ":8443", "address to listen on")
		base := fset.String("base", "", "path the routes are served under, e.g. /sovereign")
		cert := fset.String("cert", "", "TLS certificate (PEM); without it the server speaks plain HTTP")
		key := fset.String("key", "", "TLS key (PEM)")
		if fset.Parse(args[1:]) != nil || *store == "" || fset.NArg() != 0 || (*cert == "") != (*key == "") {
			return usage()
		}
		srv := &http.Server{Addr: *addr, Handler: handler(*store, *base), ReadHeaderTimeout: 10 * time.Second}
		log.Printf("handover-stub: serving %s/api/v1/handover/finalise/{id} and %s/api/v1/deployments/{id}/custody on %s", *base, *base, *addr)
		var err error
		if *cert != "" {
			err = srv.ListenAndServeTLS(*cert, *key)
		} else {
			err = srv.ListenAndServe()
		}
		log.Printf("handover-stub: %v", err)
		return 1
	case "seed":
		id := fset.String("id", "", "deployment id")
		fqdn := fset.String("fqdn", "", "the child's Sovereign FQDN")
		state := fset.String("state", stateHandedOver, "held or handed-over")
		regions := fset.Int("regions", 2, "regions of the child")
		tokenOut := fset.String("token-out", "", "file the release token is written to")
		sessionOut := fset.String("session-out", "", "file the owner session is written to")
		if fset.Parse(args[1:]) != nil || *store == "" || fset.NArg() != 0 {
			return usage()
		}
		if err := seed(*store, *id, *fqdn, *state, *regions, *tokenOut, *sessionOut); err != nil {
			fmt.Fprintln(os.Stderr, "handover-stub seed:", err)
			return 1
		}
		return 0
	case "parent-key":
		keyOut := fset.String("key-out", "", "file the private key is written to (PEM)")
		jwkOut := fset.String("jwk-out", "", "file the public key is written to (JWK)")
		if fset.Parse(args[1:]) != nil || fset.NArg() != 0 {
			return usage()
		}
		if err := parentKey(*keyOut, *jwkOut); err != nil {
			fmt.Fprintln(os.Stderr, "handover-stub parent-key:", err)
			return 1
		}
		return 0
	case "parent-token":
		keyFile := fset.String("key-file", "", "the parent's private hand-over key (PEM)")
		fqdn := fset.String("fqdn", "", "the Sovereign the token is for")
		purpose := fset.String("purpose", "", "the hand-over route the token is for")
		headerOut := fset.String("header-out", "", "file the request header is written to")
		if fset.Parse(args[1:]) != nil || fset.NArg() != 0 {
			return usage()
		}
		if err := parentToken(*keyFile, *fqdn, *purpose, *headerOut); err != nil {
			fmt.Fprintln(os.Stderr, "handover-stub parent-token:", err)
			return 1
		}
		return 0
	case "s3-probe":
		url := fset.String("url", "", "the S3 store, e.g. http://s3.parent.test:8333")
		access := fset.String("access", "", "access key")
		secretFile := fset.String("secret-file", "", "file that holds the secret key")
		bucket := fset.String("bucket", "", "bucket to create")
		if fset.Parse(args[1:]) != nil || *url == "" || *access == "" || *secretFile == "" || *bucket == "" || fset.NArg() != 0 {
			return usage()
		}
		b, err := os.ReadFile(*secretFile) // #nosec G304 -- the secret file the caller names
		if err != nil {
			fmt.Fprintln(os.Stderr, "handover-stub s3-probe:", err)
			return 1
		}
		if err := s3Probe(&http.Client{Timeout: 20 * time.Second}, *url, *access, strings.TrimSpace(string(b)), *bucket); err != nil {
			fmt.Fprintln(os.Stderr, "handover-stub s3-probe:", err)
			return 1
		}
		fmt.Printf("the S3 store at %s takes a request signed with its key and refuses one signed with another secret and one not signed\n", *url)
		return 0
	case "api-probe":
		url := fset.String("url", "", "the parent's API, e.g. https://console.parent.test/sovereign")
		ca := fset.String("ca", "", "certificate authority (PEM) the API's certificate is checked with")
		id := fset.String("id", "", "deployment id of the child")
		sessionFile := fset.String("session-file", "", "file that holds the owner session")
		tokenFile := fset.String("token-file", "", "file that holds the release token")
		if fset.Parse(args[1:]) != nil || *url == "" || *ca == "" || *id == "" || *sessionFile == "" || *tokenFile == "" || fset.NArg() != 0 {
			return usage()
		}
		vals := map[string]string{}
		for name, p := range map[string]string{"ca": *ca, "session": *sessionFile, "token": *tokenFile} {
			b, err := os.ReadFile(p) // #nosec G304 -- a file the caller names
			if err != nil {
				fmt.Fprintln(os.Stderr, "handover-stub api-probe:", err)
				return 1
			}
			vals[name] = string(b)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(vals["ca"])) {
			fmt.Fprintln(os.Stderr, "handover-stub api-probe: no certificate in", *ca)
			return 1
		}
		c := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
		if err := apiProbe(c, *url, *id, strings.TrimSpace(vals["session"]), strings.TrimSpace(vals["token"])); err != nil {
			fmt.Fprintln(os.Stderr, "handover-stub api-probe:", err)
			return 1
		}
		fmt.Printf("the parent's API at %s holds the child %s and refuses what the parent refuses\n", *url, *id)
		return 0
	}
	return usage()
}

func main() { os.Exit(run(os.Args[1:])) }
