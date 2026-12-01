package meter

// Tests of rule 8: the back end upstream, the model gateway of a parent Sovereign, reached over
// https with the credential of a file and without the identity headers.

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// upstreamRig is a TLS back end that keeps the headers of every request it gets, and the meter
// in front of it with one back end upstream whose credential is the file key.
type upstreamRig struct {
	t       *testing.T
	pub     *fakePublisher
	handler *Handler
	key     string // the path of the credential file
	backend *httptest.Server
	mu      sync.Mutex
	got     []http.Header // the headers of each request the back end got
	hosts   []string      // the Host of each request the back end got
}

func newUpstreamRig(t *testing.T) *upstreamRig {
	t.Helper()
	rg := &upstreamRig{t: t, pub: &fakePublisher{}, key: filepath.Join(t.TempDir(), "key")}
	rg.backend = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rg.mu.Lock()
		rg.got = append(rg.got, r.Header.Clone())
		rg.hosts = append(rg.hosts, r.Host)
		rg.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completion(usageWithCache))
	}))
	t.Cleanup(rg.backend.Close)
	h, err := NewHandler(Config{
		Backends:  map[string]Backend{"meter-upstream": {Name: "upstream", URL: rg.backend.URL, CredentialFile: rg.key}},
		Publisher: rg.pub,
		Source:    testSource,
		Orgs:      noOrgs(),
		Logger:    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		Transport: rg.backend.Client().Transport,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	rg.handler = h
	return rg
}

// writeKey writes content to the credential file.
func (rg *upstreamRig) writeKey(content string) {
	rg.t.Helper()
	if err := os.WriteFile(rg.key, []byte(content), 0o600); err != nil {
		rg.t.Fatal(err)
	}
}

// do sends one request for the alias agent-default through the meter, with the identity headers
// the gateway sets and an Authorization header a caller might have left.
func (rg *upstreamRig) do() (int, string) {
	rg.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://meter-upstream/v1/chat/completions", strings.NewReader(`{"model":"agent-default","messages":[]}`))
	for k, vs := range identityHeaders() {
		req.Header[k] = vs
	}
	req.Header.Set("Authorization", "Bearer caller-token")
	w := httptest.NewRecorder()
	rg.handler.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func (rg *upstreamRig) requests() []http.Header {
	rg.mu.Lock()
	defer rg.mu.Unlock()
	return append([]http.Header(nil), rg.got...)
}

func TestUpstreamGetsTheKeyAndNoIdentity(t *testing.T) {
	rg := newUpstreamRig(t)
	rg.writeKey("ovk_abcdefghijklmnopqrstuvwxyz234567abcdefgh\n")
	if status, body := rg.do(); status != http.StatusOK {
		t.Fatalf("response = %d %s, want 200", status, body)
	}
	got := rg.requests()
	if len(got) != 1 {
		t.Fatalf("the back end got %d requests, want 1", len(got))
	}
	if a := got[0].Values("Authorization"); !reflect.DeepEqual(a, []string{"Bearer ovk_abcdefghijklmnopqrstuvwxyz234567abcdefgh"}) {
		t.Fatalf("Authorization = %q, want the one value Bearer and the file's key", a)
	}
	for name := range got[0] {
		if strings.HasPrefix(strings.ToLower(name), "x-openova-") {
			t.Errorf("the back end got the identity header %s: %q", name, got[0].Values(name))
		}
	}
	if id := got[0].Get(HeaderRequestID); id != "req-0000001" {
		t.Errorf("x-request-id = %q, want req-0000001", id)
	}
	rg.mu.Lock()
	host := rg.hosts[0]
	rg.mu.Unlock()
	if want := strings.TrimPrefix(rg.backend.URL, "https://"); host != want {
		t.Errorf("Host = %q, want the back end's host %q", host, want)
	}
	evs := rg.pub.events()
	want := []Measure{{MeterInput, 304}, {MeterCacheRead, 1536}, {MeterOutput, 212}, {MeterRequests, 1}}
	if len(evs) != 1 || evs[0].Organization != "acme" || evs[0].Alias != "agent-default" || !reflect.DeepEqual(evs[0].Measures, want) {
		t.Fatalf("events = %+v, want one of Organization acme, alias agent-default and the measures %v", evs, want)
	}
	if rec, ok := rg.handler.Ring().Get("req-0000001"); !ok || rec.Backend != "upstream" || rec.Status != StatusOK {
		t.Fatalf("ring entry = %+v, want back end upstream, status ok", rec)
	}
}

func TestUpstreamWithoutAUsableKeyGets502AndIsNotForwarded(t *testing.T) {
	cases := []struct {
		name    string
		content *string // nil: no file
	}{
		{"no file", nil},
		{"empty file", ptr("")},
		{"white space only", ptr(" \n\t\n")},
		{"two words", ptr("ovk_a ovk_b\n")},
		{"a control character", ptr("ovk_a\x01b")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rg := newUpstreamRig(t)
			if c.content != nil {
				rg.writeKey(*c.content)
			}
			status, body := rg.do()
			var e struct {
				Error struct{ Code string } `json:"error"`
			}
			if err := json.Unmarshal([]byte(body), &e); err != nil || status != http.StatusBadGateway || e.Error.Code != "backend_error" {
				t.Fatalf("response = %d %s, want 502 backend_error", status, body)
			}
			if n := len(rg.requests()); n != 0 {
				t.Fatalf("the back end got %d requests, want 0", n)
			}
			if n := len(rg.pub.events()); n != 0 {
				t.Fatalf("%d events, want 0", n)
			}
			if rec, ok := rg.handler.Ring().Get("req-0000001"); !ok || rec.Status != StatusError || rec.HTTPStatus != http.StatusBadGateway || rec.Published {
				t.Fatalf("ring entry = %+v, want status error, httpStatus 502, nothing published", rec)
			}
		})
	}
}

func TestUpstreamReadsTheKeyForEveryRequest(t *testing.T) {
	rg := newUpstreamRig(t)
	rg.writeKey("ovk_first")
	rg.do()
	rg.writeKey("ovk_second")
	rg.do()
	got := rg.requests()
	if len(got) != 2 || got[0].Get("Authorization") != "Bearer ovk_first" || got[1].Get("Authorization") != "Bearer ovk_second" {
		t.Fatalf("the back end got %d requests with Authorization %q, want Bearer ovk_first then Bearer ovk_second", len(got), authorizations(got))
	}
}

func TestBackendWithoutACredentialFileKeepsTheHeaders(t *testing.T) {
	var got http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completion(usageWithCache))
	}))
	t.Cleanup(backend.Close)
	h, err := NewHandler(Config{Backends: map[string]Backend{"meter-simulation": {Name: "simulation", URL: backend.URL}},
		Publisher: &fakePublisher{}, Source: testSource, Orgs: noOrgs(), Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://meter-simulation/v1/chat/completions", strings.NewReader(`{"model":"agent-default","messages":[]}`))
	for k, vs := range identityHeaders() {
		req.Header[k] = vs
	}
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got == nil || got.Get(HeaderOrganization) != "acme" || got.Get(HeaderPrincipal) != "correlator" || got.Get("Authorization") != "" {
		t.Fatalf("the back end inside the Sovereign got %v, want the identity headers and no Authorization", got)
	}
}

func TestACredentialFileNeedsHTTPSAndAnAbsolutePath(t *testing.T) {
	m, err := ParseBackends(`{"meter-upstream": {"backend": "upstream", "url": "https://models.parent.example.org", "credentialFile": "/var/run/secrets/openova/upstream/key"}}`)
	if err != nil || m["meter-upstream"].CredentialFile != "/var/run/secrets/openova/upstream/key" || m["meter-upstream"].URL != "https://models.parent.example.org" {
		t.Fatalf("ParseBackends = %+v, %v", m, err)
	}
	for _, doc := range []string{
		`{"meter-upstream": {"backend": "upstream", "url": "http://models.parent.example.org", "credentialFile": "/var/run/secrets/openova/upstream/key"}}`,
		`{"meter-upstream": {"backend": "upstream", "url": "https://models.parent.example.org", "credentialFile": "upstream/key"}}`,
	} {
		if _, err := ParseBackends(doc); err == nil || !strings.Contains(err.Error(), "a credential file needs an https URL and an absolute path") {
			t.Errorf("%s: error %v, want the refusal of the credential file", doc, err)
		}
	}
	_, err = NewHandler(Config{Backends: map[string]Backend{"meter-upstream": {Name: "upstream", URL: "http://models.parent.example.org", CredentialFile: "/key"}},
		Publisher: &fakePublisher{}, Source: testSource, Orgs: noOrgs()})
	if err == nil || !strings.Contains(err.Error(), "a credential file needs an https URL and an absolute path") {
		t.Fatalf("NewHandler with a credential file over http: error %v, want the refusal", err)
	}
}

func ptr(s string) *string { return &s }

func authorizations(hs []http.Header) []string {
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		out = append(out, h.Get("Authorization"))
	}
	return out
}
