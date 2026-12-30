package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// fakeAPI stands in for the console API: it signs sessions with one key,
// refuses a session of another key and renews the key for the step's token.
type fakeAPI struct {
	n        int               // the number of the key in use
	sessions map[string]string // session to the key that signed it
	renewals int
	log      *[]string

	refuse    int    // the code the renewal is answered with instead
	keepsOld  bool   // a session of an older key is still accepted
	servesOld bool   // the older key is still served to verifiers
	answer    string // the renewal's answer instead of its own
	clock     *time.Time
	validFor  time.Duration

	f            *fixture
	refuseLogins int  // the code the call for the regions' logins is answered with
	keepsLogins  bool // the kubeconfigs stay as they are
}

func (a *fakeAPI) key() string { return fmt.Sprintf("kid-%d", a.n) }

// signIn is a person signing in.
func (a *fakeAPI) signIn() string {
	s := fmt.Sprintf("session-%d-%d", a.n, len(a.sessions))
	a.sessions[s] = a.key()
	return s
}

func (a *fakeAPI) accepts(session string) bool {
	k, ok := a.sessions[session]
	return ok && (a.keepsOld || k == a.key())
}

func (a *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "POST /api/v1/internal/region-logins/renew":
		a.renewLogins(w, r)
	case "POST /api/v1/internal/session-key/renew":
		if r.Header.Get("Authorization") != "Bearer step-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if a.refuse != 0 {
			w.WriteHeader(a.refuse)
			_, _ = w.Write([]byte(`{"error":"renew-failed","detail":"the key could not be stored"}`))
			return
		}
		probe, old := a.signIn(), a.key()
		a.n++
		a.renewals++
		*a.log = append(*a.log, "renew")
		if a.answer != "" {
			_, _ = w.Write([]byte(a.answer))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"replaced": old, "key": a.key(), "probe": probe, "expiresAt": a.clock.Add(a.validFor)})
	case "GET /api/v1/whoami":
		c, err := r.Cookie("catalyst_session")
		if err != nil || !a.accepts(c.Value) {
			w.WriteHeader(http.StatusUnauthorized)
		}
	case "GET /api/v1/auth/signers.jwks":
		keys := []map[string]string{{"kid": a.key()}}
		if a.servesOld {
			keys = append(keys, map[string]string{"kid": "kid-1"})
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"keys": keys})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newAPI(t *testing.T, f *fixture) {
	t.Helper()
	f.api = &fakeAPI{n: 1, f: f, sessions: map[string]string{}, log: f.log, clock: f.own.clock, validFor: 10 * time.Minute}
	srv := httptest.NewServer(f.api)
	t.Cleanup(srv.Close)
	f.cfg.apiURL, f.d.saToken = srv.URL, "step-token"
	f.own.rolls = map[string]*fakeRoll{mcpDeployment: {generation: 1}}
}

// fakeRoll is a Deployment that a change of its Pod template rolls.
type fakeRoll struct {
	generation int64
	restarted  string
	stuck      bool // an older Pod stays
}

func (d *fakeRoll) json() []byte {
	replicas := 1
	if d.stuck && d.generation > 1 {
		replicas = 2
	}
	return []byte(fmt.Sprintf(`{"metadata":{"generation":%d},"spec":{"replicas":1},"status":{"observedGeneration":%d,"replicas":%d,"updatedReplicas":1}}`,
		d.generation, d.generation, replicas))
}

func (f *fakeCluster) patch(_ context.Context, path string, body []byte) error {
	d := f.rolls[path]
	if d == nil {
		return errors.New("no such object: " + path)
	}
	var p struct {
		Spec struct {
			Template struct {
				Metadata struct{ Annotations map[string]string }
			}
		}
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return err
	}
	d.generation++
	d.restarted = p.Spec.Template.Metadata.Annotations["kubectl.kubernetes.io/restartedAt"]
	*f.log = append(*f.log, f.name+" roll "+path[strings.LastIndex(path, "/")+1:])
	return nil
}

// TestAnOlderSessionIsRefusedAfterTheRelease: a session signed before the step
// is refused after it and a new one is accepted; the reader of the published
// keys runs with the new one; the status names both keys; the evidence holds
// neither the session nor the token of the proof.
func TestAnOlderSessionIsRefusedAfterTheRelease(t *testing.T) {
	f := newFixture(t, "minted")
	mcp := f.own.rolls[mcpDeployment]
	before := f.api.signIn()
	ev, err := run(context.Background(), f.cfg, f.d)
	if err != nil {
		t.Fatal(err)
	}
	if f.api.accepts(before) {
		t.Fatal("a session signed before the release is accepted after it")
	}
	if !f.api.accepts(f.api.signIn()) {
		t.Fatal("nobody can sign in after the release")
	}
	st := f.status()
	if st["release.session-key-renew"] != "done" || st["sessionKey.id"] != "kid-2" || st["sessionKey.replaced"] != "kid-1" {
		t.Fatalf("status %v", st)
	}
	if mcp.generation != 2 || mcp.restarted == "" {
		t.Fatalf("openova-mcp was not restarted: %+v", mcp)
	}
	said := strings.Join(ev, "\n")
	for s := range f.api.sessions {
		if strings.Contains(said, s) {
			t.Fatalf("the evidence carries a session: %s", said)
		}
	}
	if strings.Contains(said, "step-token") {
		t.Fatalf("the evidence carries the token of the step: %s", said)
	}
}

// TestTheStepMayRestartTheWorkloadItNames: the Role of the step names the
// Deployment the step restarts. Case 99 of the chart's contract test holds the
// Role's name against the tool server's own render.
func TestTheStepMayRestartTheWorkloadItNames(t *testing.T) {
	raw, err := os.ReadFile("../../../../../platform/self-sovereign-cutover/chart/templates/rbac.yaml")
	if err != nil {
		t.Fatal(err)
	}
	name := mcpDeployment[strings.LastIndex(mcpDeployment, "/")+1:]
	want := `"resources" (list "deployments") "resourceNames" (list "` + name + `") "verbs" (list "get" "patch")`
	if !strings.Contains(string(raw), want) {
		t.Fatalf("no Role of the step grants get and patch on the Deployment %s it restarts", name)
	}
}

// TestSessionKeyRenewFails: whatever keeps the renewal from being proven leaves
// the sub-step not done and the parent not asked, and the next run ends well.
func TestSessionKeyRenewFails(t *testing.T) {
	const peerAPI = "/apis/apps/v1/namespaces/catalyst-system/deployments/catalyst-api"
	for name, tc := range map[string]struct {
		break_ func(f *fixture)
		heal   func(f *fixture)
		want   string
		// renewed: the failure comes after the new key is in use.
		renewed bool
	}{
		"a region cannot be reached": {func(f *fixture) { f.peer.down = errors.New("no route") }, func(f *fixture) { f.peer.down = nil }, "region r2: ", false},
		"a region has an API of its own": {func(f *fixture) { f.peer.rolls = map[string]*fakeRoll{peerAPI: {generation: 1}} },
			func(f *fixture) { f.peer.rolls = nil }, "region r2 runs a console API of its own", false},
		"the API cannot store the key": {func(f *fixture) { f.api.refuse = 500 }, func(f *fixture) { f.api.refuse = 0 }, "HTTP 500 renew-failed the key could not be stored", false},
		"the API refuses the step":     {func(f *fixture) { f.api.refuse = 403 }, func(f *fixture) { f.api.refuse = 0 }, "HTTP 403", false},
		"the answer names no new key": {func(f *fixture) { f.api.answer = `{"replaced":"kid-1","key":"kid-1","probe":"p"}` },
			func(f *fixture) { f.api.answer = "" }, "names no new key", true},
		"the older session is accepted": {func(f *fixture) { f.api.keepsOld = true }, func(f *fixture) { f.api.keepsOld = false }, "HTTP 200, want 401", true},
		"the older session had expired": {func(f *fixture) { f.api.validFor = -time.Second }, func(f *fixture) { f.api.validFor = time.Minute }, "proves nothing", true},
		"the older key is served":       {func(f *fixture) { f.api.servesOld = true }, func(f *fixture) { f.api.servesOld = false }, "signs sessions with", true},
		"the tool server is not found": {func(f *fixture) { f.own.rolls = nil },
			func(f *fixture) { f.own.rolls = map[string]*fakeRoll{mcpDeployment: {generation: 1}} }, "the tool server, which holds the published keys from its start on, is not found", false},
		"an older reader stays": {func(f *fixture) { f.own.rolls = map[string]*fakeRoll{mcpDeployment: {generation: 1, stuck: true}} },
			func(f *fixture) { f.own.rolls[mcpDeployment].stuck = false }, "still has a Pod from before the renewal", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "minted")
			before := f.api.signIn()
			tc.break_(f)
			_, err := run(context.Background(), f.cfg, f.d)
			if err == nil || !strings.Contains(err.Error(), "session-key-renew: ") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run: %v", err)
			}
			if strings.Contains(err.Error(), "step-token") {
				t.Fatalf("the error carries the token: %v", err)
			}
			st := f.status()
			if st["release.session-key-renew"] != "" || st["sessionKey.id"] != "" || f.calls != 0 || st["custodyHolder"] != "" {
				t.Fatalf("after the failure: status %v, parent calls %d", st, f.calls)
			}
			if got := f.api.renewals > 0; got != tc.renewed {
				t.Fatalf("renewed %v, want %v", got, tc.renewed)
			}
			tc.heal(f)
			if _, err := run(context.Background(), f.cfg, f.d); err != nil {
				t.Fatalf("second run: %v", err)
			}
			if f.api.accepts(before) || f.status()["sessionKey.id"] != f.api.key() || f.calls != 1 {
				t.Fatalf("after the second run: status %v, parent calls %d", f.status(), f.calls)
			}
		})
	}
}

// TestSessionKeyRenewWaitsForTheParentsAccessToEnd: the key is renewed only
// after no access of the parent is left, with the time an API server may
// remember a deleted token for.
func TestSessionKeyRenewWaitsForTheParentsAccessToEnd(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	r := f.releaser(t)
	if _, _, err := r.sessionKeyRenew(ctx); err == nil || !strings.Contains(err.Error(), "the parent's access is not ended") || f.api.renewals != 0 {
		t.Fatalf("before access-revoke: %v, renewals %d", err, f.api.renewals)
	}
	if _, _, err := r.accessRevoke(ctx); err != nil {
		t.Fatal(err)
	}
	at := *f.own.clock
	if _, _, err := r.sessionKeyRenew(ctx); err != nil || f.own.clock.Sub(at) < 10*time.Second {
		t.Fatalf("after access-revoke: %v, waited %s", err, f.own.clock.Sub(at))
	}
}

// TestProofFailsWhileAnotherSessionKeyIsInUse: the custody proof fails while
// the API signs with another key than the renewed one, as after an older copy
// of its volume came back, and the next run renews the key again.
func TestProofFailsWhileAnotherSessionKeyIsInUse(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	if _, err := run(ctx, f.cfg, f.d); err != nil {
		t.Fatal(err)
	}
	f.api.n = 1
	r := f.releaser(t)
	if _, facts, err := r.custodyProof(ctx); err == nil || !strings.Contains(err.Error(), `signs sessions with "kid-1"`) || facts != nil {
		t.Fatalf("custody-proof: %v %v", err, facts)
	}
	delete(f.status(), "custodyHolder")
	if _, err := run(ctx, f.cfg, f.d); err != nil || f.api.renewals != 2 || f.calls != 1 || f.status()["sessionKey.id"] != f.api.key() {
		t.Fatalf("rerun: %v, renewals %d, parent calls %d, status %v", err, f.api.renewals, f.calls, f.status())
	}
}
