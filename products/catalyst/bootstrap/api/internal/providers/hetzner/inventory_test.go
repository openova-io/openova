package hetzner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The server list and the liveness probe read a fake Hetzner Cloud API
// (httptest); no test reaches the cloud. The token is a placeholder of the
// fake API, and no answer or error may carry it.

const (
	fakeToken = "placeholder-of-the-fake-api"
	sov1      = "sov1.omani.works"
	dep1      = "0123456789abcdef"
	prefix1   = "catalyst-sov1-omani-works-01234567"
)

var fakeCreds = providers.ProviderCreds{Raw: map[string]string{"hcloud_token": fakeToken}}

// fakeServer is one entry of a page of the fake server list.
type fakeServer struct {
	ID         int64          `json:"id"`
	Name       string         `json:"name"`
	Status     string         `json:"status"`
	Datacenter map[string]any `json:"datacenter"`
	ServerType map[string]any `json:"server_type"`
	PublicNet  map[string]any `json:"public_net"`
	PrivateNet []any          `json:"private_net"`
}

func srv(id int64, name, status string) fakeServer {
	return fakeServer{
		ID: id, Name: name, Status: status,
		Datacenter: map[string]any{"location": map[string]any{"name": "fsn1"}},
		ServerType: map[string]any{"name": "cpx52"},
		PublicNet:  map[string]any{"ipv4": map[string]any{"ip": "198.51.100." + strconv.FormatInt(id, 10)}},
		PrivateNet: []any{map[string]any{"ip": "10.0.1." + strconv.FormatInt(id, 10)}},
	}
}

// pageBody is one page of the server list; next 0 is the last page.
func pageBody(t *testing.T, page, next int, servers ...fakeServer) string {
	t.Helper()
	var n any
	if next != 0 {
		n = next
	}
	if servers == nil {
		servers = []fakeServer{}
	}
	b, err := json.Marshal(map[string]any{
		"servers": servers,
		"meta":    map[string]any{"pagination": map[string]any{"page": page, "per_page": perPage, "next_page": n}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fakeAPI answers each request with answer(page) and records every request.
type fakeAPI struct {
	mu       sync.Mutex
	requests []*http.Request
}

func (f *fakeAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func newFakeAPI(t *testing.T, answer func(w http.ResponseWriter, r *http.Request, page int)) (*Provider, *fakeAPI, *httptest.Server) {
	t.Helper()
	f := &fakeAPI{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Clone(context.Background()))
		f.mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/servers" || r.Header.Get("Authorization") != "Bearer "+fakeToken {
			http.Error(w, `{"error":{"code":"not_found","message":"unexpected request"}}`, http.StatusNotFound)
			return
		}
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil {
			http.Error(w, `{"error":{"code":"invalid_input","message":"no page"}}`, http.StatusBadRequest)
			return
		}
		answer(w, r, page)
	}))
	t.Cleanup(s.Close)
	return &Provider{api: s.URL + "/v1", client: s.Client()}, f, s
}

// pages answers page n with bodies[n-1] and status 200.
func pages(bodies ...string) func(http.ResponseWriter, *http.Request, int) {
	return func(w http.ResponseWriter, _ *http.Request, page int) {
		if page < 1 || page > len(bodies) {
			http.Error(w, `{"error":{"code":"invalid_input","message":"no such page"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(bodies[page-1]))
	}
}

func names(in []providers.ServerInfo) []string {
	out := []string{}
	for _, s := range in {
		out = append(out, s.Name)
	}
	return out
}

func asProber(t *testing.T, p *Provider) providers.LivenessProber {
	t.Helper()
	prober, ok := any(p).(providers.LivenessProber)
	if !ok {
		t.Fatal("the Hetzner adapter does not implement providers.LivenessProber")
	}
	return prober
}

// TestListServers_TwoPagesByThePrefix — the list is read page after page to
// the last one, and holds exactly the servers whose names carry the
// deployment's prefix, from both pages, with their fields; the servers of
// another deployment of the same Sovereign, of another Sovereign and of
// nothing of ours are left out. A server that moved across the page boundary
// while the list was read is listed once; the list is sorted by name.
func TestListServers_TwoPagesByThePrefix(t *testing.T) {
	worker := srv(5, prefix1+"-nbg1-w1", "initializing")
	worker.PublicNet = map[string]any{"ipv4": nil}
	worker.PrivateNet = []any{}
	p, f, _ := newFakeAPI(t, pages(
		pageBody(t, 1, 2,
			worker,
			srv(2, "catalyst-sov1-omani-works-89abcdef-cp1", "running"),
			srv(3, "bastion-openova", "running"),
		),
		pageBody(t, 2, 0,
			srv(4, "catalyst-sov10-omani-works-01234567-cp1", "running"),
			srv(1, prefix1+"-cp1", "running"),
			worker,
		),
	))
	got, err := p.ListServers(context.Background(), dep1, sov1, fakeCreds)
	if err != nil {
		t.Fatalf("ListServers: %v", err)
	}
	if want := []string{prefix1 + "-cp1", prefix1 + "-nbg1-w1"}; !reflect.DeepEqual(names(got), want) {
		t.Fatalf("ListServers = %v, want %v", names(got), want)
	}
	want := []providers.ServerInfo{
		{ID: "1", Name: prefix1 + "-cp1", Region: "fsn1", PublicIP: "198.51.100.1", PrivateIP: "10.0.1.1", Status: "running", Labels: map[string]string{"server_type": "cpx52"}},
		{ID: "5", Name: prefix1 + "-nbg1-w1", Region: "fsn1", Status: "creating", Labels: map[string]string{"server_type": "cpx52"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListServers = %+v, want %+v", got, want)
	}
	if f.count() != 2 {
		t.Fatalf("the fake API got %d requests, want 2 (one per page)", f.count())
	}
	for i, r := range f.requests {
		if q := r.URL.Query(); q.Get("page") != strconv.Itoa(i+1) || q.Get("per_page") != "50" {
			t.Errorf("request %d asked %s, want page=%d and per_page=50", i+1, r.URL.RawQuery, i+1)
		}
	}
}

// TestListServers_MatchEndsAtTheSeparator — the prefix of one Sovereign
// never selects a name that only begins with it. sov1 does not list the
// servers of sov10, nor a server whose name continues its prefix without the
// dash (catalyst-sov1-omani-works-012345670-…): that name carries no
// deployment identity of sov1, so the list is not known.
func TestListServers_MatchEndsAtTheSeparator(t *testing.T) {
	p, _, _ := newFakeAPI(t, pages(pageBody(t, 1, 0,
		srv(1, prefix1+"-cp1", "running"),
		srv(2, "catalyst-sov10-omani-works-01234567-cp1", "running"),
		srv(3, "catalyst-sov10-omani-works-01234567-w1", "running"),
	)))
	got, err := p.ListServers(context.Background(), dep1, sov1, fakeCreds)
	if err != nil || !reflect.DeepEqual(names(got), []string{prefix1 + "-cp1"}) {
		t.Fatalf("ListServers(sov1) = %v, %v; want only %s-cp1", names(got), err, prefix1)
	}

	p, _, _ = newFakeAPI(t, pages(pageBody(t, 1, 0,
		srv(1, prefix1+"-cp1", "running"),
		srv(2, prefix1+"0-cp1", "running"),
	)))
	got, err = p.ListServers(context.Background(), dep1, sov1, fakeCreds)
	if err == nil || got != nil || !strings.Contains(err.Error(), prefix1+"0-cp1") {
		t.Fatalf("ListServers with %s0-cp1 in the project = %v, %v; want not known, naming that server", prefix1, names(got), err)
	}
}

// TestNameScope_EveryCase — the prefix comes from the FQDN and the first 8
// characters of the deployment id, as the module contract names resources.
// An empty or absent FQDN, and a deployment id that is too short or not
// hexadecimal, is refused with a sentence; it never widens to the project.
func TestNameScope_EveryCase(t *testing.T) {
	for _, tc := range []struct {
		fqdn, dep string
		want      string // "" = refused
	}{
		{sov1, dep1, prefix1},
		{" " + sov1 + " ", " " + dep1 + " ", prefix1},
		{sov1, "01234567", prefix1},
		{"a.b.c", "deadbeef00000000", "catalyst-a-b-c-deadbeef"},
		{"", dep1, ""},
		{"   ", dep1, ""},
		{sov1, "", ""},
		{sov1, "0123456", ""},
		{sov1, "0123456g89abcdef", ""},
		{sov1, "ABCDEF0123456789", ""},
		{sov1, "0123-456789abcde", ""},
	} {
		s, err := newNameScope(tc.fqdn, tc.dep)
		if tc.want == "" {
			if err == nil || s.prefix != "" || !strings.Contains(err.Error(), "never lists the whole project") {
				t.Errorf("newNameScope(%q, %q) = %q, %v; want a refusal that says it never lists the whole project", tc.fqdn, tc.dep, s.prefix, err)
			}
			continue
		}
		if err != nil || s.prefix != tc.want {
			t.Errorf("newNameScope(%q, %q) = %q, %v; want %q", tc.fqdn, tc.dep, s.prefix, err, tc.want)
		}
	}
}

// TestListServers_RefusedBeforeTheCloud — a refused identity and a missing
// token end the call before any request, with a sentence, for both calls.
func TestListServers_RefusedBeforeTheCloud(t *testing.T) {
	p, f, _ := newFakeAPI(t, pages(pageBody(t, 1, 0, srv(1, prefix1+"-cp1", "running"))))
	for _, tc := range []struct {
		name, fqdn, dep string
		creds           providers.ProviderCreds
		want            string
	}{
		{"empty FQDN", "", dep1, fakeCreds, "the Sovereign FQDN is empty"},
		{"empty deployment id", sov1, "", fakeCreds, "8 lowercase hexadecimal"},
		{"short deployment id", sov1, "0123", fakeCreds, "8 lowercase hexadecimal"},
		{"no token", sov1, dep1, providers.ProviderCreds{}, "no hcloud_token"},
		{"empty token", sov1, dep1, providers.ProviderCreds{Raw: map[string]string{"hcloud_token": ""}}, "no hcloud_token"},
	} {
		got, err := p.ListServers(context.Background(), tc.dep, tc.fqdn, tc.creds)
		if err == nil || got != nil || !strings.Contains(err.Error(), "are not known") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: ListServers = %v, %v; want not known: %s", tc.name, got, err, tc.want)
		}
		alive, err := asProber(t, p).HasLiveInfrastructure(context.Background(), tc.dep, tc.fqdn, tc.creds)
		if !alive || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: HasLiveInfrastructure = %v, %v; want true and not known: %s", tc.name, alive, err, tc.want)
		}
	}
	if f.count() != 0 {
		t.Fatalf("the fake API got %d requests; a refused call must not reach the cloud", f.count())
	}
}

// TestListServers_NotKnownIsNeverNone — every way a page cannot be read ends
// the call with an error that names the reason and no list, and the probe
// answers true with that reason: never an empty list, never "gone".
func TestListServers_NotKnownIsNeverNone(t *testing.T) {
	ok1 := pageBody(t, 1, 2, srv(1, "catalyst-sov1-omani-works-89abcdef-cp1", "running"))
	status := func(code int, body string) func(http.ResponseWriter, *http.Request, int) {
		return func(w http.ResponseWriter, _ *http.Request, page int) {
			if page == 1 {
				_, _ = w.Write([]byte(ok1))
				return
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		}
	}
	raw := func(body string) func(http.ResponseWriter, *http.Request, int) {
		return func(w http.ResponseWriter, _ *http.Request, _ int) { _, _ = w.Write([]byte(body)) }
	}
	for _, tc := range []struct {
		name    string
		answer  func(http.ResponseWriter, *http.Request, int)
		timeout time.Duration
		want    []string
	}{
		{name: "rate limit on page 2", answer: status(http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded","message":"limit of 3600 requests per hour reached"}}`), want: []string{"page 2", "rate limit", "rate_limit_exceeded"}},
		{name: "token refused", answer: status(http.StatusUnauthorized, `{"error":{"code":"unauthorized","message":"unable to authenticate"}}`), want: []string{"page 2", "status 401", "unauthorized"}},
		{name: "server error without a body", answer: status(http.StatusBadGateway, ``), want: []string{"page 2", "status 502"}},
		{name: "a page that is not JSON", answer: status(http.StatusOK, `<html>maintenance</html>`), want: []string{"page 2", "not a server list"}},
		{name: "a page without the servers key", answer: raw(`{"meta":{"pagination":{"page":1,"next_page":null}}}`), want: []string{"page 1", "no servers key"}},
		{name: "a page that does not say what follows", answer: raw(`{"servers":[]}`), want: []string{"page 1", "whether another page follows"}},
		{name: "a next page that points back", answer: raw(`{"servers":[],"meta":{"pagination":{"page":1,"next_page":1}}}`), want: []string{"page 1", "cannot be read to its end"}},
		{name: "a negative next page", answer: raw(`{"servers":[],"meta":{"pagination":{"page":1,"next_page":-3}}}`), want: []string{"page 1", "page -3", "cannot be read to its end"}},
		{name: "a next page 0", answer: raw(`{"servers":[],"meta":{"pagination":{"page":1,"next_page":0}}}`), want: []string{"page 1", "page 0", "cannot be read to its end"}},
		{name: "a page larger than 8 MiB", answer: raw(pageBody(t, 1, 0, srv(1, prefix1+"-"+strings.Repeat("x", maxPageBytes), "running"))), want: []string{"page 1", "larger than 8388608 bytes"}},
		{name: "a list without an end", answer: func(w http.ResponseWriter, _ *http.Request, page int) {
			_, _ = w.Write([]byte(pageBody(t, page, page+1)))
		}, want: []string{"more than 200 pages"}},
		{name: "a timeout", answer: func(_ http.ResponseWriter, r *http.Request, _ int) { <-r.Context().Done() }, timeout: 100 * time.Millisecond, want: []string{"page 1", "deadline exceeded"}},
		{name: "a server of the Sovereign without a deployment identity", answer: raw(pageBody(t, 1, 0,
			srv(1, prefix1+"-cp1", "running"),
			srv(2, "catalyst-sov1-omani-works-cp1", "running"),
		)), want: []string{`"catalyst-sov1-omani-works-cp1"`, "no deployment identity"}},
		{name: "the Sovereign's bare name", answer: raw(pageBody(t, 1, 0, srv(1, "catalyst-sov1-omani-works", "running"))), want: []string{"no deployment identity"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, _ := newFakeAPI(t, tc.answer)
			ctx := context.Background()
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}
			got, err := p.ListServers(ctx, dep1, sov1, fakeCreds)
			if err == nil || got != nil {
				t.Fatalf("ListServers = %v, %v; want not known and no list", names(got), err)
			}
			for _, w := range append([]string{`servers of deployment "` + dep1 + `" are not known`}, tc.want...) {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("ListServers error %q does not say %q", err, w)
				}
			}
			if strings.Contains(err.Error(), fakeToken) {
				t.Errorf("the error carries the token: %q", err)
			}
			alive, perr := asProber(t, p).HasLiveInfrastructure(ctx, dep1, sov1, fakeCreds)
			if !alive || perr == nil || perr.Error() != err.Error() {
				t.Errorf("HasLiveInfrastructure = %v, %v; want true and the same reason as ListServers", alive, perr)
			}
		})
	}
}

// TestListServers_TransportError — an API that cannot be reached is not
// known.
func TestListServers_TransportError(t *testing.T) {
	p, _, s := newFakeAPI(t, pages(pageBody(t, 1, 0)))
	s.Close()
	got, err := p.ListServers(context.Background(), dep1, sov1, fakeCreds)
	if err == nil || got != nil || !strings.Contains(err.Error(), "page 1 of the server list") {
		t.Fatalf("ListServers = %v, %v; want not known at page 1", got, err)
	}
}

// TestHasLiveInfrastructure_PerDeployment — the probe answers alive when a
// server carries the deployment's prefix, in any state (a server being
// deleted is still there), and not alive only when every page was read and
// none does, though the project holds other Sovereigns' and other
// deployments' servers.
func TestHasLiveInfrastructure_PerDeployment(t *testing.T) {
	others := []fakeServer{
		srv(2, "catalyst-sov1-omani-works-89abcdef-cp1", "running"),
		srv(3, "catalyst-sov10-omani-works-01234567-cp1", "running"),
		srv(4, "bastion-openova", "running"),
	}
	for _, tc := range []struct {
		name   string
		bodies []string
		alive  bool
	}{
		{"own server running on page 2", []string{pageBody(t, 1, 2, others...), pageBody(t, 2, 0, srv(1, prefix1+"-cp1", "running"))}, true},
		{"own server being deleted", []string{pageBody(t, 1, 0, append(others, srv(1, prefix1+"-w1", "deleting"))...)}, true},
		{"own server off", []string{pageBody(t, 1, 0, srv(1, prefix1+"-cp1", "off"))}, true},
		{"only other servers, two pages", []string{pageBody(t, 1, 2, others[:2]...), pageBody(t, 2, 0, others[2:]...)}, false},
		{"an empty project", []string{pageBody(t, 1, 0)}, false},
	} {
		p, f, _ := newFakeAPI(t, pages(tc.bodies...))
		alive, err := asProber(t, p).HasLiveInfrastructure(context.Background(), dep1, sov1, fakeCreds)
		if err != nil || alive != tc.alive {
			t.Errorf("%s: HasLiveInfrastructure = %v, %v; want %v, nil", tc.name, alive, err, tc.alive)
		}
		if f.count() != len(tc.bodies) {
			t.Errorf("%s: the fake API got %d requests, want %d (every page)", tc.name, f.count(), len(tc.bodies))
		}
	}
}

// TestInventory_ReadOnly — both calls only read: every request is a GET of
// the server list, nothing else.
func TestInventory_ReadOnly(t *testing.T) {
	p, f, _ := newFakeAPI(t, pages(pageBody(t, 1, 2, srv(1, prefix1+"-cp1", "running")), pageBody(t, 2, 0)))
	if _, err := p.ListServers(context.Background(), dep1, sov1, fakeCreds); err != nil {
		t.Fatal(err)
	}
	if _, err := asProber(t, p).HasLiveInfrastructure(context.Background(), dep1, sov1, fakeCreds); err != nil {
		t.Fatal(err)
	}
	if f.count() != 4 {
		t.Fatalf("the fake API got %d requests, want 4", f.count())
	}
	for _, r := range f.requests {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/servers" {
			t.Errorf("request %s %s; the adapter may only read the server list", r.Method, r.URL.Path)
		}
	}
}

// TestServerStatus_EveryState — every state of a Hetzner server maps to a
// state of providers.ServerInfo; one it does not know is "error".
func TestServerStatus_EveryState(t *testing.T) {
	for in, want := range map[string]string{
		"running": "running", "initializing": "creating", "starting": "creating", "rebuilding": "creating",
		"migrating": "creating", "stopping": "stopped", "off": "stopped", "deleting": "deleting",
		"unknown": "error", "": "error",
	} {
		if got := serverStatus(in); got != want {
			t.Errorf("serverStatus(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestLivenessProber_Registered — the registered adapter has the capability,
// so the janitor's failed-record probe finds it through providers.As, and
// its ListServers no longer answers providers.ErrNotSupported.
func TestLivenessProber_Registered(t *testing.T) {
	if _, ok, err := providers.As[providers.LivenessProber](Name); err != nil || !ok {
		t.Fatalf("As[LivenessProber](%q) = %v, %v; want the adapter", Name, ok, err)
	}
	_, err := New().ListServers(context.Background(), "", sov1, fakeCreds)
	if err == nil || errors.Is(err, providers.ErrNotSupported) {
		t.Fatalf("ListServers with no deployment id = %v; want a refusal, not ErrNotSupported", err)
	}
}
