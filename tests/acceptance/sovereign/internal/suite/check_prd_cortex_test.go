package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// prdCortexFake is the Sovereign of check PRD-G01: the Organization objects, kcadm.sh in the
// Keycloak pod, the HelmRelease of bp-bge, the Service of bp-cortex, the helper of a test
// Organization, and two HTTP servers for the forwarded Keycloak and cortex. Keycloak issues a token
// for the password and the client that the script of the check set up, with the audience and the
// lifespan that script gives the client. Cortex accepts a token of that audience that has not
// expired, and trims a search to the documents the token's user may read under the sources the check
// installed: a document uploaded with readers is read by those readers and by a manager of its
// source, any other by the readers and the managers of its source. broken names the one rule that
// cortex (or the Sovereign) does not keep in a case.
type prdCortexFake struct {
	t              *testing.T
	mu             sync.Mutex
	broken         string
	realm          string            // status.perOrgRealm.realmName of the Organization; "" names none
	kcErr          error             // the error of every kcadm.sh run
	services, hrs  string            // the Services of bp-cortex, the HelmReleases
	modes          []string          // the MODE of every kcadm.sh run, in order
	users          map[string]string // user name -> password
	clients        map[string]prdKCClient
	calls          []string // the helper's calls and the forwards, in order
	stopped        []string // the forwards that were stopped
	values         map[string]any
	clock, paused  time.Duration // the time the pauses added up to, and the longest pause
	tokens         map[string]prdKCToken
	docs           []prdCortexDoc
	kc, cortex     *httptest.Server
	ensureErr, ins error
}

type prdKCClient struct {
	audience string
	life     time.Duration // 0: the realm's default, longer than any test
}

type prdKCToken struct {
	user, client string
	issued       time.Duration
}

type prdCortexDoc struct {
	id, source, text string
	readers          []string
}

type prdCortexSource struct {
	ID        string `json:"id"`
	Connector struct {
		Type string `json:"type"`
	} `json:"connector"`
	Access struct {
		Readers  []string `json:"readers"`
		Managers []string `json:"managers"`
	} `json:"access"`
}

var (
	prdLifespanRE = regexp.MustCompile(`access\.token\.lifespan"=([0-9]+)`)
	prdAudienceRE = regexp.MustCompile(`"included\.custom\.audience":"([^"]+)"`)
)

func (f *prdCortexFake) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch a := strings.Join(args, " "); a {
	case "get organizations.orgs.openova.io -o json":
		// Another Organization first, and the one of the check under another object name: the
		// slug decides.
		status := ""
		if f.realm != "" {
			status = `, "status": {"perOrgRealm": {"realmName": "` + f.realm + `"}}`
		}
		return []byte(`{"items": [{"metadata": {"name": "acme"}, "spec": {"slug": "acme"}, "status": {"perOrgRealm": {"realmName": "acme"}}},
			{"metadata": {"name": "org-7f3a"}, "spec": {"slug": "gate-prd-g01"}` + status + `}]}`), nil
	case "-n keycloak exec -i keycloak-0 -c keycloak -- sh -s":
		b, _ := io.ReadAll(stdin)
		return nil, f.kcadm(string(b))
	case "get helmreleases.helm.toolkit.fluxcd.io -A -o json":
		return []byte(f.hrs), nil
	case "-n gate-prd-g01 get services -l catalyst.openova.io/blueprint=bp-cortex -o json":
		return []byte(f.services), nil
	}
	f.t.Errorf("unexpected kubectl call %v", args)
	return nil, errors.New("unexpected kubectl call")
}

// kcadm does what the script of the check does in the Keycloak pod: its four lines REALM, MODE,
// PAIRS and CLIENTS, then the users and clients it deletes and, with MODE up, creates.
func (f *prdCortexFake) kcadm(script string) error {
	f.modes = append(f.modes, "?")
	head, body := map[string]string{}, script
	for _, k := range []string{"REALM", "MODE", "PAIRS", "CLIENTS"} {
		line, rest, _ := strings.Cut(body, "\n")
		v, ok := strings.CutPrefix(line, k+"=")
		if !ok {
			return fmt.Errorf("the script starts with %q, not %s=", line, k)
		}
		head[k], body = strings.Trim(v, "'"), rest
	}
	f.modes[len(f.modes)-1] = head["MODE"]
	if f.kcErr != nil {
		return f.kcErr
	}
	if head["REALM"] != f.realm {
		return fmt.Errorf("Realm not found: %s", head["REALM"])
	}
	for _, p := range strings.Fields(head["PAIRS"]) {
		u, _, _ := strings.Cut(p, ":")
		delete(f.users, u)
	}
	for _, c := range strings.Fields(head["CLIENTS"]) {
		delete(f.clients, c)
	}
	if head["MODE"] != "up" {
		return nil
	}
	audience := ""
	if m := prdAudienceRE.FindStringSubmatch(body); m != nil {
		audience = m[1]
	}
	for _, line := range strings.Split(body, "\n") {
		w := strings.Fields(line)
		if len(w) < 2 || w[0] != "client" {
			continue
		}
		c := prdKCClient{}
		if strings.Contains(line, `"$aud"`) {
			c.audience = audience
		}
		if m := prdLifespanRE.FindStringSubmatch(line); m != nil {
			s, _ := strconv.Atoi(m[1])
			c.life = time.Duration(s) * time.Second
		}
		f.clients[w[1]] = c
	}
	for _, p := range strings.Fields(head["PAIRS"]) {
		u, pw, _ := strings.Cut(p, ":")
		f.users[u] = pw
	}
	return nil
}

func (f *prdCortexFake) fixture() *prdFixture {
	log := func(s string) { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }
	return &prdFixture{
		ensure: func(_ context.Context, _ *CheckContext, slug string) error { log("ensure " + slug); return f.ensureErr },
		remove: func(_ context.Context, _ *CheckContext, slug string) error { log("remove " + slug); return nil },
		install: func(_ context.Context, _ *CheckContext, org, bp, name string, values map[string]any) error {
			log("install " + org + " " + bp + " " + name)
			b, _ := json.Marshal(values)
			f.mu.Lock()
			defer f.mu.Unlock()
			f.values = map[string]any{}
			_ = json.Unmarshal(b, &f.values)
			return f.ins
		},
		forward: func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
			to := fmt.Sprintf("%s/%s:%d", ns, svc, port)
			log("forward " + to)
			srv := map[string]*httptest.Server{"keycloak/keycloak:80": f.kc, "gate-prd-g01/cortex-bp-cortex:8080": f.cortex}[to]
			if srv == nil {
				return "", nil, errors.New("no Service " + to)
			}
			return strings.TrimPrefix(srv.URL, "http://"), func() { f.mu.Lock(); f.stopped = append(f.stopped, "forward "+to); f.mu.Unlock() }, nil
		},
		index: 300 * time.Millisecond, every: time.Millisecond,
		pause: func(_ context.Context, d time.Duration) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.clock += d
			f.paused = max(f.paused, d)
		},
	}
}

// token serves the password grant of the realm.
func (f *prdCortexFake) token(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	_, known := f.clients[r.PostForm.Get("client_id")]
	pw, user := f.users[r.PostForm.Get("username")]
	if r.URL.Path != "/realms/"+f.realm+"/protocol/openid-connect/token" || r.PostForm.Get("grant_type") != "password" || !known || !user || pw != r.PostForm.Get("password") {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error": "invalid_grant"}`)
		return
	}
	t := fmt.Sprintf("tok-%d", len(f.tokens))
	f.tokens[t] = prdKCToken{user: r.PostForm.Get("username"), client: r.PostForm.Get("client_id"), issued: f.clock}
	_ = json.NewEncoder(w).Encode(map[string]string{"access_token": t})
}

// caller is the principal of the request's token, or false: the request gets 401.
func (f *prdCortexFake) caller(r *http.Request) (string, bool) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return "", f.broken == "no token"
	}
	t, ok := f.tokens[raw]
	if !ok {
		return "", false
	}
	c := f.clients[t.client]
	switch {
	case c.audience != prdCortexApp && f.broken != "audience":
		return "", false
	case c.life > 0 && f.clock-t.issued > c.life && f.broken != "expiry":
		return "", false
	case c.life > 0 && f.broken == "short refused":
		return "", false
	}
	return "user:" + t.user + "@acceptance.invalid", true
}

func (f *prdCortexFake) sources() map[string]prdCortexSource {
	var v struct {
		Sources []prdCortexSource `json:"sources"`
	}
	b, _ := json.Marshal(f.values)
	_ = json.Unmarshal(b, &v)
	out := map[string]prdCortexSource{}
	for _, s := range v.Sources {
		out[s.ID] = s
	}
	return out
}

func (f *prdCortexFake) reads(p string, d prdCortexDoc) bool {
	s := f.sources()[d.source]
	switch {
	case slices.Contains(s.Access.Managers, p):
		return len(d.readers) == 0 || f.broken != "managers"
	case len(d.readers) > 0 && f.broken != "per-document":
		return slices.Contains(d.readers, p)
	}
	return slices.Contains(s.Access.Readers, p) || f.broken == "source"
}

// serve is the cortex API: upload, document state, search.
func (f *prdCortexFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.caller(r)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	reply := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	switch src, isUpload := strings.CutPrefix(r.URL.Path, "/v1/sources/"); {
	case isUpload && r.Method == http.MethodPost && strings.HasSuffix(src, "/documents"):
		s, known := f.sources()[strings.TrimSuffix(src, "/documents")]
		file, _, err := r.FormFile("file")
		switch {
		case !known:
			reply(http.StatusNotFound, map[string]string{"error": "source-not-found"})
		case s.Connector.Type != "upload":
			reply(http.StatusConflict, map[string]string{"error": "not-an-upload-source"})
		case !slices.Contains(s.Access.Managers, p) || f.broken == "upload refused":
			reply(http.StatusForbidden, map[string]string{"error": "not-manager"})
		case err != nil:
			reply(http.StatusBadRequest, map[string]string{"error": "invalid-request"})
		default:
			b, _ := io.ReadAll(file)
			d := prdCortexDoc{id: fmt.Sprintf("doc-%d", len(f.docs)), source: s.ID, text: string(b), readers: r.MultipartForm.Value["reader"]}
			f.docs = append(f.docs, d)
			reply(http.StatusAccepted, map[string]string{"documentId": d.id, "jobId": "job-" + d.id})
		}
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/documents/"):
		for _, d := range f.docs {
			if "/v1/documents/"+d.id == r.URL.Path && (f.reads(p, d) || slices.Contains(f.sources()[d.source].Access.Managers, p)) {
				reply(http.StatusOK, map[string]string{"id": d.id, "sourceId": d.source, "state": map[bool]string{true: "queued", false: "indexed"}[f.broken == "not indexed"]})
				return
			}
		}
		reply(http.StatusNotFound, map[string]string{"error": "document-not-found"})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/search":
		var q struct {
			Query string `json:"query"`
			TopK  int    `json:"topK"`
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil || q.Query == "" || q.TopK < 1 || q.TopK > 50 {
			reply(http.StatusBadRequest, map[string]string{"error": "invalid-request"})
			return
		}
		if f.broken == "search fails" {
			reply(http.StatusServiceUnavailable, map[string]string{"error": "gateway-unavailable"})
			return
		}
		res := []map[string]any{}
		for _, d := range f.docs {
			if f.reads(p, d) && strings.Contains(d.text, q.Query) {
				for c := 0; c < 2; c++ { // two chunks of each document
					res = append(res, map[string]any{"documentId": d.id, "sourceId": d.source, "chunk": map[string]any{"id": fmt.Sprintf("%s-%d", d.id, c)}})
				}
			}
		}
		if f.broken == "unknown result" {
			res = append(res, map[string]any{"documentId": "doc-99"})
		}
		reply(http.StatusOK, map[string]any{"results": res})
	default:
		http.NotFound(w, r)
	}
}

func TestPrdG01(t *testing.T) {
	const (
		hrs      = `{"items": [{"metadata": {"name": "bp-bge", "namespace": "flux-system"}, "spec": {"targetNamespace": "model-serving", "chart": {"spec": {"chart": "bp-bge"}}, "values": {"embedding": {"dimensions": 384}}}}]}`
		services = `{"items": [{"metadata": {"name": "cortex-bp-cortex", "namespace": "gate-prd-g01"}, "spec": {"ports": [{"name": "http", "port": 8080}, {"name": "metrics", "port": 9090}]}}]}`
		all      = 13 // Organization, users, install, uploads, three searches, four refusals, users deleted, Organization removed
	)
	for name, c := range map[string]struct {
		broken, realm, services, hrs string
		set                          func(f *prdCortexFake)
		steps                        int
		want                         string
	}{
		"trimmed":                   {"", "gate-prd-g01", services, hrs, nil, all, ""},
		"narrow inherits":           {"per-document", "gate-prd-g01", services, hrs, nil, all, "as reader-b answered 200 with [b-only narrow shared], want 200 with [b-only shared]"},
		"a manager misses narrow":   {"managers", "gate-prd-g01", services, hrs, nil, all, "as manager answered 200 with [b-only shared], want 200 with [b-only narrow shared]"},
		"no source trimming":        {"source", "gate-prd-g01", services, hrs, nil, all, "as reader-a answered 200 with [b-only narrow shared], want 200 with [narrow shared]"},
		"an unknown result":         {"unknown result", "gate-prd-g01", services, hrs, nil, all, "with [narrow shared unknown document doc-99]"},
		"the search fails":          {"search fails", "gate-prd-g01", services, hrs, nil, all - 1, "as reader-a answered 503 with [], want 200"},
		"no token accepted":         {"no token", "gate-prd-g01", services, hrs, nil, all, "POST /v1/search with no token answered 200, want 401"},
		"another audience":          {"audience", "gate-prd-g01", services, hrs, nil, all, "with a token of reader-a whose aud lacks cortex answered 200, want 401"},
		"an expired token":          {"expiry", "gate-prd-g01", services, hrs, nil, all, "with the same token once it expired answered 200, want 401"},
		"the short token refused":   {"short refused", "gate-prd-g01", services, hrs, nil, all - 1, "with a fresh token of reader-a from gate-prd-g01-short answered 401, want 200"},
		"the upload refused":        {"upload refused", "gate-prd-g01", services, hrs, nil, 6, "POST /v1/sources/both/documents (shared) answered 403"},
		"not indexed":               {"not indexed", "gate-prd-g01", services, hrs, nil, 6, "timed out after 300ms; last observed: "},
		"no realm":                  {"", "", services, hrs, nil, 3, "the Organization gate-prd-g01 names no realm in status.perOrgRealm.realmName"},
		"kcadm fails":               {"", "gate-prd-g01", services, hrs, func(f *prdCortexFake) { f.kcErr = errors.New("exit status 1") }, 4, "kcadm.sh up in keycloak/keycloak-0: exit status 1"},
		"the Organization not done": {"", "gate-prd-g01", services, hrs, func(f *prdCortexFake) { f.ensureErr = errors.New("the Organization gate-prd-g01 is failed") }, 2, "the Organization gate-prd-g01 is failed"},
		"the install fails":         {"", "gate-prd-g01", services, hrs, func(f *prdCortexFake) { f.ins = errors.New("HTTP 409") }, 5, "HTTP 409"},
		"no bp-bge release":         {"", "gate-prd-g01", services, `{"items": []}`, nil, 5, "0 HelmReleases of bp-bge target namespace model-serving"},
		"two cortex Services":       {"", "gate-prd-g01", `{"items": [{"metadata": {"name": "a"}, "spec": {"ports": [{"port": 8080}]}}, {"metadata": {"name": "b"}, "spec": {"ports": [{"port": 8080}]}}]}`, hrs, nil, 5, "namespace gate-prd-g01 holds 2 Services of bp-cortex, want one with a port"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &prdCortexFake{t: t, broken: c.broken, realm: c.realm, services: c.services, hrs: c.hrs,
				users: map[string]string{}, clients: map[string]prdKCClient{}, tokens: map[string]prdKCToken{}}
			if c.set != nil {
				c.set(f)
			}
			f.kc, f.cortex = httptest.NewServer(http.HandlerFunc(f.token)), httptest.NewServer(http.HandlerFunc(f.serve))
			defer f.kc.Close()
			defer f.cortex.Close()
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(prdG01ID, StateExpectedFail)}}, []Check{prdCortexCheck{kubectl: f.kubectl, fx: f.fixture()}}, cc, true)
			res := r.run.Checks[0]
			if (c.want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, c.want) || len(r.run.Steps) != c.steps {
				t.Errorf("status %s, reason %q, %d steps; want %d steps and a reason that holds %q (empty: PASS); failed steps %v", res.Status, res.Reason, len(r.run.Steps), c.steps, c.want, failedSteps(r))
			}
			// The Organization is ensured first and removed last, once; every forward is stopped; once
			// the realm is known, the last kcadm.sh run deletes, and no user or client is left.
			calls, forwards := strings.Join(f.calls, ", "), []string{}
			for _, s := range f.calls {
				if strings.HasPrefix(s, "forward ") {
					forwards = append(forwards, s)
				}
			}
			if !strings.HasPrefix(calls, "ensure gate-prd-g01") || !strings.HasSuffix(calls, "remove gate-prd-g01") || strings.Count(calls, "remove ") != 1 ||
				strings.Join(forwards, " ") != strings.Join(f.stopped, " ") {
				t.Errorf("calls %s; forwards stopped %v", calls, f.stopped)
			}
			if c.realm != "" && f.ensureErr == nil && (len(f.modes) != 2 || f.modes[0] != "up" || f.modes[1] != "down" || f.kcErr == nil && len(f.users)+len(f.clients) != 0) {
				t.Errorf("kcadm.sh ran %v and left users %v and clients %v; want up, then down, and nothing left", f.modes, f.users, f.clients)
			}
			if c.want != "" {
				return
			}
			// The parameters of the install: the embedding of the bp-bge release, the two sources and
			// their access; and the pause before the expired token outlasts its lifespan.
			b, _ := json.Marshal(f.values)
			want := `{"models":{"chat":{"alias":"conformance-echo"},"embed":{"alias":"embed-default","dimensions":384}},"sources":[` +
				`{"access":{"managers":["user:gate-prd-g01-manager@acceptance.invalid"],"readers":["user:gate-prd-g01-reader-a@acceptance.invalid","user:gate-prd-g01-reader-b@acceptance.invalid"]},"connector":{"type":"upload"},"id":"both","parse":{"profile":"text"},"title":"Gate check both"},` +
				`{"access":{"managers":["user:gate-prd-g01-manager@acceptance.invalid"],"readers":["user:gate-prd-g01-reader-b@acceptance.invalid"]},"connector":{"type":"upload"},"id":"only-b","parse":{"profile":"text"},"title":"Gate check only-b"}]}`
			if string(b) != want || calls != "ensure gate-prd-g01, install gate-prd-g01 bp-cortex cortex, forward gate-prd-g01/cortex-bp-cortex:8080, forward keycloak/keycloak:80, remove gate-prd-g01" || f.paused <= prdShortLife || len(f.docs) != 3 {
				t.Errorf("installed %s, calls %s, paused %s, documents %v", b, calls, f.paused, f.docs)
			}
		})
	}
}
