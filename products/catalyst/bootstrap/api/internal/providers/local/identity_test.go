package local

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
)

// testIdentity is the identity of testFQDN and testID.
const testIdentity = testPrefix

// keyDriver answers the part of the container engine's API the identity
// uses: the ping and the volumes with their labels. A create of a name that
// exists returns the existing volume unchanged, as the engine does.
type keyDriver struct {
	mu      sync.Mutex
	volumes map[string]map[string]string // name -> labels
	// fail answers the status instead for the next calls of "METHOD /path"
	// (a path ending in * matches its prefix): the count of calls to fail.
	fail map[string]int
	// beforeCreate runs before a create; a test makes a race with it.
	beforeCreate func(name string)
	bodies       []string // the body of every create
}

func newKeyDriver() *keyDriver {
	return &keyDriver{volumes: map[string]map[string]string{}, fail: map[string]int{}}
}

func (d *keyDriver) failNext(key string, n int) { d.mu.Lock(); d.fail[key] = n; d.mu.Unlock() }

func (d *keyDriver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := r.Method + " " + r.URL.Path
	for k, n := range d.fail {
		if n > 0 && (k == key || (strings.HasSuffix(k, "*") && strings.HasPrefix(key, strings.TrimSuffix(k, "*")))) {
			d.fail[k] = n - 1
			http.Error(w, "refused by the test", http.StatusInternalServerError)
			return
		}
	}
	switch {
	case key == "GET /_ping":
		_, _ = w.Write([]byte("OK"))
	case key == "POST /volumes/create":
		var in struct {
			Name   string
			Labels map[string]string
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		b, _ := json.Marshal(in)
		d.bodies = append(d.bodies, string(b))
		if d.beforeCreate != nil {
			d.beforeCreate(in.Name)
		}
		if _, ok := d.volumes[in.Name]; !ok {
			d.volumes[in.Name] = in.Labels
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"Name": in.Name, "Labels": d.volumes[in.Name]})
	case key == "GET /volumes":
		var f map[string][]string
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f); err != nil || len(f["label"]) != 1 {
			http.Error(w, "bad filters", http.StatusBadRequest)
			return
		}
		k, v, _ := strings.Cut(f["label"][0], "=")
		out := []map[string]any{}
		for name, labels := range d.volumes {
			if labels[k] == v {
				out = append(out, map[string]any{"Name": name, "Labels": labels})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": out})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/volumes/"):
		labels, ok := d.volumes[strings.TrimPrefix(r.URL.Path, "/volumes/")]
		if !ok {
			http.Error(w, "no such volume", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Name": strings.TrimPrefix(r.URL.Path, "/volumes/"), "Labels": labels})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/volumes/"):
		name := strings.TrimPrefix(r.URL.Path, "/volumes/")
		if _, ok := d.volumes[name]; !ok {
			http.Error(w, "no such volume", http.StatusNotFound)
			return
		}
		delete(d.volumes, name)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "not served by the test: "+key, http.StatusNotImplemented)
	}
}

// keys are the key ids of identity, sorted.
func (d *keyDriver) keys(identity string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, labels := range d.volumes {
		if labels[labelIdentity] == identity {
			out = append(out, labels[labelKeyID])
		}
	}
	sort.Strings(out)
	return out
}

// startKeyDriver serves d over TCP and returns the operator credential.
func startKeyDriver(t *testing.T, d *keyDriver) providers.ProviderCreds {
	t.Helper()
	outboundtest.StandIns(t)
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return providers.ProviderCreds{Raw: map[string]string{credRunnerSocket: "tcp://" + u.Host}}
}

// signed is op with the key of out.
func signed(op providers.ProviderCreds, out providers.IdentityOutput) providers.ProviderCreds {
	raw := map[string]string{credRunnerSocket: op.Get(credRunnerSocket)}
	raw[credAccessKey], raw[credSecretKey] = out.Creds.Get(credAccessKey), out.Creds.Get(credSecretKey)
	return providers.ProviderCreds{Raw: raw}
}

func mintIn(creds providers.ProviderCreds, request string) providers.IdentityInput {
	return providers.IdentityInput{Creds: creds, DeploymentID: testID, SovereignFQDN: testFQDN, RequestID: request}
}

// probe is ProbeKey of the key of out; a probe that is not known fails t.
func probe(t *testing.T, p *Provider, op providers.ProviderCreds, out providers.IdentityOutput) bool {
	t.Helper()
	ok, err := p.ProbeKey(context.Background(), signed(op, out))
	if err != nil {
		t.Fatalf("probe of %s: not known: %v", out.KeyID, err)
	}
	return ok
}

// noSecret fails t when err holds a secret of outs.
func noSecret(t *testing.T, err error, outs ...providers.IdentityOutput) {
	t.Helper()
	for _, o := range outs {
		if s := o.Creds.Get(credSecretKey); err != nil && s != "" && strings.Contains(err.Error(), s) {
			t.Fatalf("the error holds a secret: %v", err)
		}
	}
}

func TestIdentityMintProbeRotateRevoke(t *testing.T) {
	ctx, p, d := context.Background(), New(), newKeyDriver()
	op := startKeyDriver(t, d)

	k1, err := p.MintIdentity(ctx, mintIn(op, "mint-1"))
	if err != nil {
		t.Fatal(err)
	}
	if k1.Identity != testIdentity || k1.KeyID == "" || k1.Creds.Get(credAccessKey) != k1.KeyID || len(k1.Creds.Get(credSecretKey)) != 64 || k1.Creds.Get(credRunnerSocket) != op.Get(credRunnerSocket) {
		t.Fatalf("mint answered %+v", k1)
	}
	if !probe(t, p, op, k1) {
		t.Fatal("the minted key is not accepted")
	}
	k2, err := p.RotateKey(ctx, mintIn(signed(op, k1), "rotate-1"))
	if err != nil {
		t.Fatal(err)
	}
	if k2.Identity != testIdentity || k2.KeyID == k1.KeyID || k2.Creds.Get(credSecretKey) == k1.Creds.Get(credSecretKey) {
		t.Fatalf("rotate answered %+v after %+v", k2, k1)
	}
	if !probe(t, p, op, k2) || !probe(t, p, op, k1) {
		t.Fatal("after rotate both keys must be live")
	}
	if err := p.RevokeKey(ctx, providers.IdentityInput{Creds: signed(op, k2), KeyID: k1.KeyID}); err != nil {
		t.Fatal(err)
	}
	if probe(t, p, op, k1) || !probe(t, p, op, k2) {
		t.Fatal("after the revoke of the old key it must be rejected and the new one accepted")
	}
	if err := p.RevokeKey(ctx, providers.IdentityInput{Creds: signed(op, k2), KeyID: k2.KeyID}); err != nil {
		t.Fatal(err)
	}
	if probe(t, p, op, k2) || len(d.keys(testIdentity)) != 0 {
		t.Fatalf("the revoke of the last key retires the identity; keys left %v", d.keys(testIdentity))
	}
	for _, b := range d.bodies {
		if strings.Contains(b, k1.Creds.Get(credSecretKey)) || strings.Contains(b, k2.Creds.Get(credSecretKey)) {
			t.Fatalf("a secret reached the machine driver: %s", b)
		}
	}
}

// idEnv is the state of one case of TestIdentityFailurePoints.
type idEnv struct {
	ctx    context.Context
	p      *Provider
	d      *keyDriver
	op     providers.ProviderCreds
	k1, k2 providers.IdentityOutput // the first key; the second, when the case rotated before the call
}

// TestIdentityFailurePoints fails each call of a rotation (mint the new key,
// read it back, list, delete the old key) at each point once, checks the
// state the failure leaves (the key the caller holds stays live: two live
// keys is the safe failure; never a third key) and that a repeat of the same
// call converges.
func TestIdentityFailurePoints(t *testing.T) {
	mintR := func(e *idEnv) (providers.IdentityOutput, error) { return e.p.MintIdentity(e.ctx, mintIn(e.op, "m")) }
	rotateR := func(r string) func(e *idEnv) (providers.IdentityOutput, error) {
		return func(e *idEnv) (providers.IdentityOutput, error) {
			return e.p.RotateKey(e.ctx, mintIn(signed(e.op, e.k1), r))
		}
	}
	revokeOld := func(e *idEnv) (providers.IdentityOutput, error) {
		return providers.IdentityOutput{}, e.p.RevokeKey(e.ctx, providers.IdentityInput{Creds: signed(e.op, e.k2), KeyID: e.k1.KeyID})
	}
	third := 0
	cases := []struct {
		name            string
		minted, rotated bool           // the identity holds k1; and k2
		fail            string         // the call of the machine driver that fails once
		before          func(e *idEnv) // runs before the call
		call            func(e *idEnv) (providers.IdentityOutput, error)
		lost            bool   // the call succeeds and its answer is lost
		after, final    int    // keys after the call, and after its repeat
		k1Live          bool   // the key k1 is live after the call
		refused         bool   // the repeat is refused too
		says            string // the refusal says
	}{
		{name: "mint: the create fails", fail: "POST /volumes/create", call: mintR, after: 0, final: 1},
		{name: "mint: the read back fails", fail: "GET /volumes/catalyst-*", call: mintR, after: 1, final: 1},
		{name: "mint: the listing fails", fail: "GET /volumes", call: mintR, after: 0, final: 1},
		{name: "mint: the answer is lost", call: mintR, lost: true, after: 1, final: 1},
		{name: "mint of another request on a minted identity", minted: true, call: mintR, after: 1, final: 1, k1Live: true, refused: true, says: "already holds 1 key(s) of another request"},
		{name: "rotate: the create fails", minted: true, fail: "POST /volumes/create", call: rotateR("r"), after: 1, final: 2, k1Live: true},
		{name: "rotate: the read back fails", minted: true, fail: "GET /volumes/catalyst-*", call: rotateR("r"), after: 2, final: 2, k1Live: true},
		{name: "rotate: the listing fails", minted: true, fail: "GET /volumes", call: rotateR("r"), after: 1, final: 2, k1Live: true},
		{name: "rotate: the answer is lost", minted: true, call: rotateR("r"), lost: true, after: 2, final: 2, k1Live: true},
		{name: "rotate: the replace of a lost key fails at the create", minted: true, call: rotateR("r"), after: 1, final: 2, k1Live: true,
			before: func(e *idEnv) {
				if _, err := e.p.RotateKey(e.ctx, mintIn(signed(e.op, e.k1), "r")); err != nil {
					panic(err)
				}
				e.d.failNext("POST /volumes/create", 1)
			}},
		{name: "rotate: the request id of the signing key", minted: true, call: rotateR("mint"), after: 1, final: 1, k1Live: true, refused: true, says: "made the key that signs the call"},
		{name: "rotate of a new request on two keys", minted: true, rotated: true, call: func(e *idEnv) (providers.IdentityOutput, error) {
			third++
			return rotateR("third-" + strings.Repeat("x", third))(e)
		}, after: 2, final: 2, k1Live: true, refused: true, says: "holds 2 keys; revoke the old key before the next rotation"},
		{name: "revoke: the delete fails", minted: true, rotated: true, fail: "DELETE /volumes/*", call: revokeOld, after: 2, final: 1, k1Live: true},
		{name: "revoke: the listing fails", minted: true, rotated: true, fail: "GET /volumes", call: revokeOld, after: 2, final: 1, k1Live: true},
		{name: "revoke: the answer is lost", minted: true, rotated: true, call: revokeOld, lost: true, after: 1, final: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := &idEnv{ctx: context.Background(), p: New(), d: newKeyDriver()}
			e.op = startKeyDriver(t, e.d)
			var err error
			if c.minted {
				if e.k1, err = e.p.MintIdentity(e.ctx, mintIn(e.op, "mint")); err != nil {
					t.Fatal(err)
				}
			}
			if c.rotated {
				if e.k2, err = e.p.RotateKey(e.ctx, mintIn(signed(e.op, e.k1), "second")); err != nil {
					t.Fatal(err)
				}
			}
			if c.before != nil {
				c.before(e)
			}
			if c.fail != "" {
				e.d.failNext(c.fail, 1)
			}
			out, err := c.call(e)
			noSecret(t, err, e.k1, e.k2, out)
			if (err == nil) != c.lost {
				t.Fatalf("the call: error %v, want an error %v", err, !c.lost)
			}
			if n := len(e.d.keys(testIdentity)); n != c.after {
				t.Fatalf("after the call %d keys, want %d", n, c.after)
			}
			if c.minted && probe(t, e.p, e.op, e.k1) != c.k1Live {
				t.Fatalf("after the call the key the caller holds is live %v, want %v", !c.k1Live, c.k1Live)
			}
			out2, err := c.call(e)
			noSecret(t, err, e.k1, e.k2, out, out2)
			if (err != nil) != c.refused || (c.says != "" && !strings.Contains(err.Error(), c.says)) {
				t.Fatalf("the repeat: error %v, want refused %v saying %q", err, c.refused, c.says)
			}
			if n := len(e.d.keys(testIdentity)); n != c.final {
				t.Fatalf("after the repeat %d keys %v, want %d", n, e.d.keys(testIdentity), c.final)
			}
			if out.KeyID != "" && out2.KeyID != "" && out.KeyID != out2.KeyID && probe(t, e.p, e.op, out) {
				t.Fatal("the key of the lost answer is live after the repeat replaced it")
			}
			if out2.KeyID != "" && !probe(t, e.p, e.op, out2) {
				t.Fatal("the key of the repeat is not live")
			}
			if c.minted && c.k1Live && !strings.HasPrefix(c.name, "revoke") && !probe(t, e.p, e.op, e.k1) {
				t.Fatal("the repeat retired the key the caller holds")
			}
		})
	}
}

// TestIdentityRace: another call takes the free slot between the listing
// and the create. The call is refused and no third key exists.
func TestIdentityRace(t *testing.T) {
	ctx, p, d := context.Background(), New(), newKeyDriver()
	op := startKeyDriver(t, d)
	k1, err := p.MintIdentity(ctx, mintIn(op, "mint"))
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.beforeCreate = func(name string) {
		d.volumes[name] = map[string]string{labelIdentity: testIdentity, labelKeyID: "lkother", labelKeyHash: "00", labelRequest: "other"}
	}
	d.mu.Unlock()
	_, err = p.RotateKey(ctx, mintIn(signed(op, k1), "r"))
	if err == nil || !strings.Contains(err.Error(), "taken by another call") {
		t.Fatalf("rotate during a race: %v", err)
	}
	if got := d.keys(testIdentity); len(got) != 2 || !probe(t, p, op, k1) {
		t.Fatalf("after the race keys %v; want the signing key and the other call's", got)
	}
}

// TestIdentitySignerRefused: rotate and revoke need a live key of the
// identity; a key of another identity rotates nothing of this one.
func TestIdentitySignerRefused(t *testing.T) {
	ctx, p, d := context.Background(), New(), newKeyDriver()
	op := startKeyDriver(t, d)
	k1, err := p.MintIdentity(ctx, mintIn(op, "mint"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := p.MintIdentity(ctx, providers.IdentityInput{Creds: op, DeploymentID: "89abcdef00000000", SovereignFQDN: testFQDN, RequestID: "mint"})
	if err != nil {
		t.Fatal(err)
	}
	wrong := signed(op, k1)
	wrong.Raw[credSecretKey] = strings.Repeat("0", 64)
	half := signed(op, k1)
	delete(half.Raw, credSecretKey)
	for name, creds := range map[string]providers.ProviderCreds{"no key": op, "half a key": half, "a wrong secret": wrong, "a key of another identity": signed(op, other)} {
		if _, err := p.RotateKey(ctx, mintIn(creds, "r")); err == nil {
			t.Errorf("rotate signed with %s was not refused", name)
		}
		if name != "a key of another identity" {
			if err := p.RevokeKey(ctx, providers.IdentityInput{Creds: creds, KeyID: k1.KeyID}); err == nil {
				t.Errorf("revoke signed with %s was not refused", name)
			}
		}
	}
	if err := p.RevokeKey(ctx, providers.IdentityInput{Creds: signed(op, other), KeyID: k1.KeyID}); err != nil {
		t.Fatal(err)
	}
	if got := d.keys(testIdentity); len(got) != 1 || !probe(t, p, op, k1) {
		t.Fatalf("a key of another identity changed this one: %v", got)
	}
	for name, in := range map[string]providers.IdentityInput{
		"mint without a request id":   {Creds: op, DeploymentID: testID, SovereignFQDN: testFQDN},
		"mint without a deployment":   {Creds: op, SovereignFQDN: testFQDN, RequestID: "x"},
		"rotate without a request id": {Creds: signed(op, k1), DeploymentID: testID, SovereignFQDN: testFQDN},
	} {
		var err error
		if strings.HasPrefix(name, "mint") {
			_, err = p.MintIdentity(ctx, in)
		} else {
			_, err = p.RotateKey(ctx, in)
		}
		if err == nil {
			t.Errorf("%s was not refused", name)
		}
	}
	if err := p.RevokeKey(ctx, providers.IdentityInput{Creds: signed(op, k1)}); err == nil {
		t.Error("revoke without a key id was not refused")
	}
}

// TestProbeKeyAnswers: accepted, rejected, and not known, which is never
// read as either.
func TestProbeKeyAnswers(t *testing.T) {
	ctx, p, d := context.Background(), New(), newKeyDriver()
	op := startKeyDriver(t, d)
	k1, err := p.MintIdentity(ctx, mintIn(op, "mint"))
	if err != nil {
		t.Fatal(err)
	}
	wrong := signed(op, k1)
	wrong.Raw[credSecretKey] = strings.Repeat("0", 64)
	unknown := signed(op, k1)
	unknown.Raw[credAccessKey] = "lknotakey"
	half := signed(op, k1)
	delete(half.Raw, credAccessKey)
	gone := providers.ProviderCreds{Raw: map[string]string{credRunnerSocket: "tcp://127.0.0.1:1"}}
	goneKey := signed(gone, k1)
	// A volume that carries the labels of a key under a name that is not a
	// key slot of its identity is no key.
	forged := signed(op, k1)
	forged.Raw[credAccessKey] = "lkforged"
	d.mu.Lock()
	for _, name := range []string{"catalyst-elsewhere-identity-1", testIdentity + "-identity-3"} {
		d.volumes[name] = map[string]string{labelIdentity: testIdentity, labelKeyID: "lkforged", labelKeyHash: d.volumes[keyVolume(testIdentity, "1")][labelKeyHash], labelRequest: "x"}
	}
	d.mu.Unlock()
	cases := []struct {
		name     string
		creds    providers.ProviderCreds
		fail     string
		accepted bool
		known    bool
	}{
		{"the key", signed(op, k1), "", true, true},
		{"the operator credential", op, "", true, true},
		{"a wrong secret", wrong, "", false, true},
		{"an unknown key", unknown, "", false, true},
		{"a key volume under a name that is no key slot", forged, "", false, true},
		{"half a key", half, "", false, false},
		{"the listing fails", signed(op, k1), "GET /volumes", false, false},
		{"the ping fails", op, "GET /_ping", false, false},
		{"no machine driver, the operator credential", gone, "", false, false},
		{"no machine driver, the key", goneKey, "", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.fail != "" {
				d.failNext(c.fail, 1)
			}
			ok, err := p.ProbeKey(ctx, c.creds)
			if (err == nil) != c.known || ok != c.accepted {
				t.Fatalf("probe: accepted %v, error %v; want accepted %v, known %v", ok, err, c.accepted, c.known)
			}
			noSecret(t, err, k1)
		})
	}
}
