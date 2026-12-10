package registrar

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/profile"
	"github.com/openova-io/openova/products/fingate/internal/registrar/registrartest"
)

// tables is a fake of the registrar's tables. lost makes every outcome answer ErrClaimLost, as
// the store does once the caller's claim has run out; short makes Begin answer it, as the store
// does when no more than SignBound of the claim remains. signings holds each signing's state and
// serial; held and heldOK are what Held answers.
type tables struct {
	mu                                                                    sync.Mutex
	rows                                                                  map[string]ClientRow
	queue                                                                 []Request
	issued                                                                map[int64]Issued
	refused                                                               map[int64]string
	erased                                                                map[int64]bool
	signings                                                              []fakeSigning
	states                                                                map[int64]string
	held                                                                  time.Duration
	heldOK                                                                bool
	passes, claims                                                        int
	failClients, failClient, failClaim, failIssue, failRefuse, failSigned error
	lost, short                                                           bool
}

// fakeSigning is one signing the fake tables hold.
type fakeSigning struct {
	ID, RequestID int64
	Serial        string
}

// newTables holds the requests in order, each claimed for a minute from now unless it names its
// own lease.
func newTables(reqs ...Request) *tables {
	for i := range reqs {
		if reqs[i].Until.IsZero() {
			reqs[i].Holder, reqs[i].Until = "fake", time.Now().Add(time.Minute)
		}
	}
	return &tables{rows: map[string]ClientRow{}, queue: reqs, issued: map[int64]Issued{}, refused: map[int64]string{}, erased: map[int64]bool{}, states: map[int64]string{}}
}

// readyTables holds the requests and the client acme.pay of the namespace bank as ready at the
// sign-in service.
func readyTables(reqs ...Request) *tables {
	tb := newTables(reqs...)
	tb.rows["acme.pay.bank"] = ClientRow{ClientID: "acme.pay.bank", PartnerID: "acme", ApplicationID: "pay",
		RedirectURIs: []string{}, Desired: StateActive, State: "ready"}
	return tb
}

func (tb *tables) State(_ context.Context, clientID string) (string, error) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return tb.rows[clientID].State, nil
}

func (tb *tables) Begin(_ context.Context, r Request) (int64, error) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	if tb.short {
		tb.done(r.ID)
		return 0, fmt.Errorf("registrar store: request %d: %w", r.ID, ErrClaimLost)
	}
	id := int64(len(tb.signings) + 1)
	tb.signings = append(tb.signings, fakeSigning{ID: id, RequestID: r.ID})
	tb.states[id] = "signing"
	return id, nil
}

func (tb *tables) Signed(_ context.Context, signing int64, serial string) error {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	if tb.failSigned != nil {
		return tb.failSigned
	}
	tb.signings[signing-1].Serial, tb.states[signing] = serial, "signed"
	return nil
}

func (tb *tables) Held(context.Context) (time.Duration, bool, error) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return tb.held, tb.heldOK, nil
}

// signing is the state and serial of one signing.
func (tb *tables) signing(id int64) (string, string) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	if id < 1 || int(id) > len(tb.signings) {
		return tb.states[id], ""
	}
	return tb.states[id], tb.signings[id-1].Serial
}

func (tb *tables) Clients(context.Context) ([]ClientRow, error) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	tb.passes++
	if tb.failClients != nil {
		return nil, tb.failClients
	}
	var out []ClientRow
	for _, r := range tb.rows {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b ClientRow) int { return strings.Compare(a.ClientID, b.ClientID) })
	return out, nil
}

// Client writes what change returns, and nothing when it returns the row unchanged, as the store
// does.
func (tb *tables) Client(_ context.Context, clientID string, change func(ClientRow) ClientRow) error {
	tb.mu.Lock()
	row, ok := tb.rows[clientID]
	tb.mu.Unlock()
	if !ok {
		row.ClientID = clientID
	}
	out := change(row)
	tb.mu.Lock()
	defer tb.mu.Unlock()
	if tb.failClient != nil {
		return tb.failClient
	}
	if out.equal(row) {
		return nil
	}
	tb.rows[clientID] = out
	return nil
}

func (tb *tables) Claim(context.Context) (Request, bool, error) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	tb.claims++
	if tb.failClaim != nil {
		return Request{}, false, tb.failClaim
	}
	if len(tb.queue) == 0 {
		return Request{}, false, nil
	}
	return tb.queue[0], true, nil
}

func (tb *tables) done(id int64) {
	if len(tb.queue) > 0 && tb.queue[0].ID == id {
		tb.queue = tb.queue[1:]
	}
}

func (tb *tables) Issue(_ context.Context, r Request, signing int64, c Issued) error {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	switch {
	case tb.failIssue != nil:
		return tb.failIssue
	case tb.lost:
		tb.done(r.ID)
		return fmt.Errorf("registrar store: request %d: %w", r.ID, ErrClaimLost)
	case tb.states[signing] != "signed" || tb.signings[signing-1].Serial != c.Serial:
		return fmt.Errorf("signing %d is %q with serial %q, not signed with %s", signing, tb.states[signing], tb.signings[signing-1].Serial, c.Serial)
	}
	tb.states[signing] = "issued"
	tb.issued[r.ID] = c
	tb.done(r.ID)
	return nil
}

func (tb *tables) Refuse(_ context.Context, r Request, message string, erase bool) error {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	switch {
	case tb.failRefuse != nil:
		return tb.failRefuse
	case tb.lost:
		tb.done(r.ID)
		return fmt.Errorf("registrar store: request %d: %w", r.ID, ErrClaimLost)
	}
	tb.refused[r.ID], tb.erased[r.ID] = message, erase
	tb.done(r.ID)
	return nil
}

func (tb *tables) outcome(id int64) (Issued, string, bool, bool) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	c, ok := tb.issued[id]
	return c, tb.refused[id], tb.erased[id], ok
}

func (tb *tables) row(clientID string) ClientRow {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return tb.rows[clientID]
}

func (tb *tables) counts() (passes, claims int) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return tb.passes, tb.claims
}

// objects is a fake of the PartnerClient objects of one namespace. A write keeps the status and
// moves the generation on, as the API server does for a resource with a status subresource.
type objects struct {
	mu            sync.Mutex
	objs          map[string]Object
	events        chan struct{}
	failPut       error
	puts, removes int
}

func newObjects() *objects {
	return &objects{objs: map[string]Object{}, events: make(chan struct{}, 1)}
}

func (f *objects) Objects() ([]Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Object
	for _, o := range f.objs {
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b Object) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (f *objects) Put(_ context.Context, o Object) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPut != nil {
		return f.failPut
	}
	old := f.objs[o.Name]
	o.Generation = old.Generation + 1
	o.ObservedGeneration, o.ClientID, o.Ready, o.Reason, o.Message = old.ObservedGeneration, old.ClientID, old.Ready, old.Reason, old.Message
	f.objs[o.Name] = o
	f.puts++
	return nil
}

func (f *objects) Remove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objs, name)
	f.removes++
	return nil
}

func (f *objects) Events() <-chan struct{} { return f.events }

func (f *objects) get(name string) (Object, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.objs[name]
	return o, ok
}

func (f *objects) set(o Object) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objs[o.Name] = o
}

// answer writes the organization controller's answer on one object, for its current generation
// or, when stale, for the one before.
func (f *objects) answer(name string, stale bool, ready, reason, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.objs[name]
	o.ObservedGeneration = o.Generation
	if stale {
		o.ObservedGeneration--
	}
	o.ClientID, o.Ready, o.Reason, o.Message = o.Name+".bank", ready, reason, message
	f.objs[name] = o
}

func (f *objects) writes() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.puts, f.removes
}

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) logf(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, a...))
}

func (l *logs) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

var errUnknownProfile = errors.New("unknown profile")

// newWorker is the registrar of the namespace bank on a fake OpenBao that signs, the tables tb
// and a fake of the namespace's PartnerClient objects. It holds no credential of the sign-in
// service: it has none to hold.
func newWorker(t *testing.T, defs *definitions.Definitions, tb *tables) (*Worker, *registrartest.Bao, *logs, *objects) {
	t.Helper()
	bao, p := newPKI(t)
	h := &definitions.Holder{}
	if defs != nil {
		h.Set(defs)
	}
	l := &logs{}
	security := func(id string) (profile.Security, error) {
		if id != "rw-4.0.0" {
			return profile.Security{}, errUnknownProfile
		}
		return rw, nil
	}
	objs := newObjects()
	return &Worker{Definitions: h, Security: security, Namespace: "bank", Objects: objs, PKI: p, Tables: tb,
		Logf: l.logf}, bao, l, objs
}

func acme(state string, apps ...definitions.Application) definitions.Partner {
	return definitions.Partner{ID: "acme", LegalName: "Acme", State: state, Applications: apps}
}

// TestOnePredicate: the client pass asks for an active partner client and the request pass
// signs a certificate on exactly the same predicate, and only once the organization controller
// answered that the client is ready.
func TestOnePredicate(t *testing.T) {
	ctx := context.Background()
	tls, jwt := app("pay", "tls_client_auth", ""), app("pay", "private_key_jwt", "https://k/1")
	bare := tls
	tls.Certificates = []definitions.Certificate{{SHA256: "pin-1", NotAfter: "2028-01-01T00:00:00Z"}}
	jwtOnly := profile.Security{ClientAuth: []string{"private_key_jwt"}, SigningAlgorithms: []string{"PS256"}}
	noAlg := profile.Security{ClientAuth: []string{"tls_client_auth"}}
	for _, c := range []struct {
		name    string
		partner definitions.Partner
		sec     profile.Security
		appID   string
		want    string
		state   string // the state the object is asked for; empty when none is written
	}{
		{"active", acme("approved", tls), rw, "pay", "", StateActive},
		// The first certificate is signed for a client that pins none yet, which is asked for
		// suspended (disabled) until the certificate is pinned.
		{"no certificate yet", acme("approved", bare), rw, "pay", "", StateSuspended},
		{"no such application", acme("approved", tls), rw, "view", "the definitions hold no application acme.view", ""},
		{"no such partner", definitions.Partner{ID: "bolt", State: "approved", Applications: []definitions.Application{tls}}, rw, "pay", "the definitions hold no application acme.pay", ""},
		{"suspended", acme("suspended", tls), rw, "pay", "the partner is suspended", ""},
		{"revoked", acme("revoked", tls), rw, "pay", "the partner is revoked", ""},
		{"authentication not allowed", acme("approved", tls), jwtOnly, "pay", "the profile does not allow the client authentication tls_client_auth", ""},
		{"no signing algorithm", acme("approved", tls), noAlg, "pay", "the profile names no signing algorithm", ""},
		{"private_key_jwt", acme("approved", jwt), rw, "pay", "private_key_jwt is not offered", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			defs := defsOf(c.partner)
			tb := newTables(Request{ID: 1, PartnerID: "acme", ApplicationID: c.appID, Text: registrartest.CSR(t, registrartest.P256(t), nil)})
			w, bao, _, objs := newWorker(t, defs, tb)
			w.Security = func(string) (profile.Security, error) { return c.sec, nil }
			if err := w.Clients(ctx, defs); err != nil {
				t.Fatal(err)
			}
			wanted := false
			for _, d := range Desired("bank", defs, c.sec) {
				wanted = wanted || (d.ClientID == "acme."+c.appID+".bank" && d.Wanted)
			}
			o, asked := objs.get("acme." + c.appID)
			if wanted != (c.want == "") || asked != (c.state != "") || (asked && o.State != c.state) {
				t.Fatalf("wanted %t, object written %t %+v, want state %q", wanted, asked, o, c.state)
			}
			if asked {
				objs.answer(o.Name, false, "True", "Ready", "the client is ready")
				if err := w.Clients(ctx, defs); err != nil || tb.row("acme.pay.bank").State != "ready" {
					t.Fatalf("answer not taken: %v %+v", err, tb.row("acme.pay.bank"))
				}
			}
			if err := w.Requests(ctx); err != nil {
				t.Fatal(err)
			}
			_, msg, _, issued := tb.outcome(1)
			if issued != (c.want == "") || !strings.HasPrefix(msg, c.want) || (c.want != "" && msg == "") || issued != (len(bao.Requests()) == 1) {
				t.Fatalf("issued %t refused %q signed %d, want %q", issued, msg, len(bao.Requests()), c.want)
			}
		})
	}
}

// TestRequestCombinations walks every combination of the request, the partner, the
// application and the answer of the signing role: a certificate is issued only when every one
// allows it, a request at fault is refused with the first reason, a private key is erased, and
// a failure of OpenBao leaves the request pending. Nothing at fault ever reaches OpenBao.
func TestRequestCombinations(t *testing.T) {
	key := registrartest.P256(t)
	valid := registrartest.CSR(t, key, nil)
	texts := map[string]string{
		"valid":       valid,
		"private-key": valid + "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n",
		"subject":     registrartest.CSR(t, key, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "acme"}}),
		"bad":         "not a request",
	}
	n := 0
	for _, rk := range []string{"valid", "private-key", "subject", "bad"} {
		for _, pk := range []string{"approved", "suspended", "unknown"} {
			for _, ak := range []string{"known", "unknown"} {
				for _, sk := range []string{"ok", "400", "500"} {
					n++
					t.Run(rk+"/"+pk+"/"+ak+"/"+sk, func(t *testing.T) {
						p := acme(pk, app("pay", "tls_client_auth", ""))
						if pk == "unknown" {
							p.ID, p.State = "other", "approved"
						}
						appID := map[string]string{"known": "pay", "unknown": "view"}[ak]
						tb := readyTables(Request{ID: 7, PartnerID: "acme", ApplicationID: appID, Text: texts[rk]})
						w, bao, l, _ := newWorker(t, defsOf(p), tb)
						switch sk {
						case "400":
							bao.SetAnswer(func(map[string]any) (int, any, bool) {
								return http.StatusBadRequest, map[string][]string{"errors": {"ttl too long"}}, true
							})
						case "500":
							bao.SetAnswer(func(map[string]any) (int, any, bool) {
								return http.StatusInternalServerError, map[string][]string{"errors": {"internal error"}}, true
							})
						}
						var refused, failed string
						erase := false
						switch {
						case rk == "private-key":
							refused, erase = ErrPrivateKey.Error(), true
						case rk == "subject":
							refused = "the request carries a name"
						case rk == "bad":
							refused = "the request is not one PEM certificate request"
						case pk == "unknown" || ak == "unknown":
							refused = "the definitions hold no application acme." + appID
						case pk == "suspended":
							refused = "the partner is suspended"
						case sk == "400":
							refused = "the signing role refused the request: ttl too long"
						case sk == "500":
							failed = `request 7: openbao: sign: answered 500: {"errors":["internal error"]}`
						}
						err := w.Requests(context.Background())
						c, msg, erased, issued := tb.outcome(7)
						reached := len(bao.Requests()) > 0
						switch {
						case failed != "":
							if err == nil || err.Error() != failed || issued || msg != "" || !reached {
								t.Fatalf("err %v issued %t refused %q reached %t, want pending with %q", err, issued, msg, reached, failed)
							}
						case refused != "":
							if err != nil || issued || !strings.HasPrefix(msg, refused) || erased != erase {
								t.Fatalf("err %v issued %t refused %q erased %t, want refused %q erased %t", err, issued, msg, erased, refused, erase)
							}
							if reached != (sk == "400" && strings.HasPrefix(refused, "the signing role")) {
								t.Fatalf("reached OpenBao %t for a request refused with %q", reached, msg)
							}
							if !strings.Contains(l.text(), "request 7 of acme."+appID+": refused: "+msg) {
								t.Fatalf("log %q", l.text())
							}
						default:
							if err != nil || !issued || msg != "" || c.Serial != "02" || len(c.SHA256) != 43 || !strings.Contains(c.PEM, "BEGIN CERTIFICATE") {
								t.Fatalf("err %v issued %t %+v refused %q", err, issued, c, msg)
							}
							if want := "request 7 of acme.pay: issued serial 02, valid until " + c.NotAfter.Format(time.RFC3339); l.text() != want {
								t.Fatalf("log %q, want %q", l.text(), want)
							}
						}
					})
				}
			}
		}
	}
	if n != 72 {
		t.Fatalf("walked %d combinations, want 72", n)
	}
}

// TestRequestsOldestFirstStopAtAFailure: a failure that is not the request's own ends the pass
// with the request still pending and the later ones untouched; the next pass goes on.
func TestRequestsOldestFirstStopAtAFailure(t *testing.T) {
	first, second, third := registrartest.CSR(t, registrartest.P256(t), nil), registrartest.CSR(t, registrartest.P256(t), nil), registrartest.CSR(t, registrartest.P256(t), nil)
	tb := readyTables(Request{ID: 1, PartnerID: "acme", ApplicationID: "pay", Text: first},
		Request{ID: 2, PartnerID: "acme", ApplicationID: "pay", Text: second},
		Request{ID: 3, PartnerID: "acme", ApplicationID: "pay", Text: third})
	w, bao, _, _ := newWorker(t, defsOf(acme("approved", app("pay", "tls_client_auth", ""))), tb)
	bao.SetAnswer(func(body map[string]any) (int, any, bool) {
		return http.StatusServiceUnavailable, map[string][]string{"errors": {"sealed"}}, body["csr"] == second
	})
	err := w.Requests(context.Background())
	if err == nil || !strings.HasPrefix(err.Error(), "request 2: openbao: sign: answered 503") {
		t.Fatalf("err %v", err)
	}
	_, _, _, one := tb.outcome(1)
	_, msg, _, two := tb.outcome(2)
	if !one || two || msg != "" || len(tb.queue) != 2 || tb.queue[0].ID != 2 {
		t.Fatalf("first issued %t, second issued %t refused %q, queue %v", one, two, msg, tb.queue)
	}
	bao.SetAnswer(nil)
	if err := w.Requests(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, _, three := tb.outcome(3); !three {
		t.Fatal("the next pass did not sign the third request")
	}
}

// TestRequestsTableFailures: an outcome the tables do not record is neither logged as made nor
// answered; an outcome refused because the claim ran out is logged and the pass goes on.
func TestRequestsTableFailures(t *testing.T) {
	valid := registrartest.CSR(t, registrartest.P256(t), nil)
	defs := defsOf(acme("approved", app("pay", "tls_client_auth", "")))
	boom := errors.New("connection reset")

	tb := readyTables(Request{ID: 1, PartnerID: "acme", ApplicationID: "pay", Text: valid})
	tb.failClaim = boom
	w, bao, _, _ := newWorker(t, defs, tb)
	if err := w.Requests(context.Background()); !errors.Is(err, boom) || err.Error() != "connection reset" || len(bao.Requests()) != 0 {
		t.Fatalf("claim failure: err %v", err)
	}

	tb = readyTables(Request{ID: 4, PartnerID: "acme", ApplicationID: "pay", Text: "not a request"})
	tb.failRefuse = boom
	w, _, l, _ := newWorker(t, defs, tb)
	if err := w.Requests(context.Background()); !errors.Is(err, boom) || err.Error() != "request 4: connection reset" || l.text() != "" {
		t.Fatalf("refuse failure: err %v log %q", err, l.text())
	}

	// The certificate is signed and its serial committed, but it is not recorded on the request:
	// the request stays pending and the signing stays 'signed'; no client row holds the
	// certificate, so it is honoured nowhere.
	tb = readyTables(Request{ID: 5, PartnerID: "acme", ApplicationID: "pay", Text: valid})
	tb.failIssue = boom
	w, bao, l, _ = newWorker(t, defs, tb)
	if err := w.Requests(context.Background()); !errors.Is(err, boom) || err.Error() != "request 5: connection reset" || l.text() != "" || len(bao.Requests()) != 1 {
		t.Fatalf("issue failure: err %v log %q", err, l.text())
	}
	if state, serial := tb.signing(1); state != "signed" || serial != "02" {
		t.Fatalf("issue failure: signing %q serial %q", state, serial)
	}

	// The serial cannot be committed: the certificate is never answered, and nothing is asked of
	// the PKI but the one signing.
	tb = readyTables(Request{ID: 7, PartnerID: "acme", ApplicationID: "pay", Text: valid})
	tb.failSigned = boom
	w, bao, l, _ = newWorker(t, defs, tb)
	if err := w.Requests(context.Background()); !errors.Is(err, boom) || len(bao.Requests()) != 1 || l.text() != "" {
		t.Fatalf("serial not committed: err %v log %q", err, l.text())
	}
	if state, _ := tb.signing(1); state != "signing" {
		t.Fatalf("serial not committed: signing %q", state)
	}
	if _, _, _, issued := tb.outcome(7); issued {
		t.Fatal("a certificate whose serial was not committed was issued")
	}

	// OpenBao signed, but its answer fails the checks: the serial is committed and the certificate
	// is never answered.
	tb = readyTables(Request{ID: 11, PartnerID: "acme", ApplicationID: "pay", Text: valid})
	w, bao, l, _ = newWorker(t, defs, tb)
	bao.SetAnswer(func(map[string]any) (int, any, bool) {
		return http.StatusOK, map[string]any{"data": map[string]any{"certificate": "junk", "serial_number": "0a"}}, true
	})
	if err := w.Requests(context.Background()); err == nil || !strings.Contains(err.Error(), "the answer holds no certificate") || l.text() != "" {
		t.Fatalf("bad answer: err %v log %q", err, l.text())
	}
	if state, serial := tb.signing(1); state != "signed" || serial != "0a" {
		t.Fatalf("bad answer: signing %q serial %q", state, serial)
	}
	if _, _, _, issued := tb.outcome(11); issued {
		t.Fatal("a certificate that fails the checks was issued")
	}

	// Before the definitions are loaded no request is signed, and none is refused.
	tb = readyTables(Request{ID: 6, PartnerID: "acme", ApplicationID: "pay", Text: valid})
	w, bao, _, _ = newWorker(t, nil, tb)
	err := w.Requests(context.Background())
	if _, msg, _, issued := tb.outcome(6); !errors.Is(err, definitions.ErrNoDefinitions) || err.Error() != "request 6: "+definitions.ErrNoDefinitions.Error() ||
		issued || msg != "" || len(bao.Requests()) != 0 {
		t.Fatalf("no definitions: err %v issued %t refused %q", err, issued, msg)
	}

	// The claim ran out after the certificate was signed and before it was recorded: it is never
	// answered, and no client row holds it, so it is honoured nowhere; its signing stays 'signed'.
	tb = readyTables(Request{ID: 8, PartnerID: "acme", ApplicationID: "pay", Text: valid}, Request{ID: 9, PartnerID: "acme", ApplicationID: "pay", Text: "not a request"})
	tb.lost = true
	w, bao, l, _ = newWorker(t, defs, tb)
	if err := w.Requests(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, msg, _, issued := tb.outcome(8); issued || msg != "" || len(bao.Requests()) != 1 ||
		l.text() != "request 8 of acme.pay: the claim ran out before serial 02 was recorded: it is not answered, and no client row holds it, so it is honoured nowhere\n"+
			"request 9 of acme.pay: the claim ran out before the refusal was recorded" {
		t.Fatalf("claim lost: issued %t refused %q log %q", issued, msg, l.text())
	}
	if state, serial := tb.signing(1); state != "signed" || serial != "02" {
		t.Fatalf("claim lost: signing %q serial %q", state, serial)
	}

	// No more than SignBound of the claim remains: the request is not signed and stays pending.
	tb = readyTables(Request{ID: 10, PartnerID: "acme", ApplicationID: "pay", Text: valid})
	tb.short = true
	w, bao, l, _ = newWorker(t, defs, tb)
	if err := w.Requests(context.Background()); err != nil || len(bao.Requests()) != 0 ||
		l.text() != "request 10 of acme.pay: less than 30s of the claim remains: not signed" {
		t.Fatalf("a short lease: err %v signed %d log %q", err, len(bao.Requests()), l.text())
	}
	if _, _, _, issued := tb.outcome(10); issued {
		t.Fatal("a request was issued with less than SignBound of its lease")
	}

	// A client the organization controller has not made ready gets no certificate.
	for state, says := range map[string]string{"": "not requested yet", "requested": "requested", "refused": "refused"} {
		tb = readyTables(Request{ID: 13, PartnerID: "acme", ApplicationID: "pay", Text: valid})
		row := tb.rows["acme.pay.bank"]
		row.State = state
		tb.rows["acme.pay.bank"] = row
		if state == "" {
			delete(tb.rows, "acme.pay.bank")
		}
		w, bao, _, _ = newWorker(t, defs, tb)
		if err := w.Requests(context.Background()); err != nil || len(bao.Requests()) != 0 {
			t.Fatalf("client %q: err %v signed %d", state, err, len(bao.Requests()))
		}
		want := "the application's partner client is not ready at the sign-in service (" + says + "): send the request again once it is"
		if _, msg, _, _ := tb.outcome(13); msg != want {
			t.Fatalf("client %q: refused %q", state, msg)
		}
	}
}

// TestSigningHasOneDeadline: the sign-in to OpenBao and the sign call share one deadline, below
// the claim's margin, which is below the lease: a PKI slower than the deadline leaves the request
// pending, signs nothing the registrar records and answers nothing.
func TestSigningHasOneDeadline(t *testing.T) {
	if SignBound >= Lease || SignBound <= 0 || SignSlack <= 0 || SignSlack >= SignBound {
		t.Fatalf("the signing bound %s, slack %s, lease %s", SignBound, SignSlack, Lease)
	}
	w := &Worker{}
	most := SignBound - SignSlack
	for set, want := range map[time.Duration]time.Duration{0: most, -time.Second: most, time.Second: time.Second,
		most - time.Nanosecond: most - time.Nanosecond, most: most, SignBound: most, Lease: most} {
		w.SignDeadline = set
		if got := w.deadline(); got != want {
			t.Errorf("deadline with %s: %s, want %s", set, got, want)
		}
	}

	valid := registrartest.CSR(t, registrartest.P256(t), nil)
	tb := readyTables(Request{ID: 1, PartnerID: "acme", ApplicationID: "pay", Text: valid})
	w, bao, l, _ := newWorker(t, defsOf(acme("approved", app("pay", "tls_client_auth", ""))), tb)
	w.SignDeadline = 100 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	bao.SetAnswer(func(map[string]any) (int, any, bool) {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		return 0, nil, false
	})
	began := time.Now()
	err := w.Requests(context.Background())
	if took := time.Since(began); err == nil || !errors.Is(err, context.DeadlineExceeded) || took > 2*time.Second {
		t.Fatalf("a slow PKI: err %v after %s", err, took)
	}
	if _, msg, _, issued := tb.outcome(1); issued || msg != "" || len(tb.queue) != 1 || l.text() != "" {
		t.Fatalf("a slow PKI: issued %t refused %q queue %d log %q", issued, msg, len(tb.queue), l.text())
	}
	if state, serial := tb.signing(1); state != "signing" || serial != "" {
		t.Fatalf("a slow PKI: signing %q serial %q", state, serial)
	}
}

// TestClients walks one partner client through the client pass: the request is recorded in the
// row before it is written as an object, the row takes only the organization controller's answer
// for exactly that request, a changed request is asked again, a dropped application is
// suspended, an emptied namespace is refilled from the rows and an object without a row is
// deleted.
func TestClients(t *testing.T) {
	ctx := context.Background()
	pay := app("pay", "tls_client_auth", "")
	pay.Certificates = []definitions.Certificate{{SHA256: "pin-1", NotAfter: "2028-01-01T00:00:00Z"}}
	defs := defsOf(acme("approved", pay))
	tb := newTables()
	w, _, l, objs := newWorker(t, defs, tb)
	pass := func(d *definitions.Definitions) ClientRow {
		t.Helper()
		if err := w.Clients(ctx, d); err != nil {
			t.Fatal(err)
		}
		return tb.row("acme.pay.bank")
	}

	row := pass(defs)
	o, ok := objs.get("acme.pay")
	if row.State != "requested" || row.Desired != StateActive || row.Message != "the request is written for the organization controller" ||
		!ok || !o.sameSpec(row) || o.State != StateActive || o.Thumbprint != "pin-1" || !slices.Equal(o.RedirectURIs, pay.RedirectURIs) ||
		o.PartnerID != "acme" || o.ApplicationID != "pay" {
		t.Fatalf("requested: row %+v object %+v", row, o)
	}
	if puts, _ := objs.writes(); puts != 1 || pass(defs).State != "requested" {
		t.Fatalf("a pass without an answer wrote %d objects", puts)
	}
	if puts, _ := objs.writes(); puts != 1 {
		t.Fatalf("an unchanged request was written again: %d", puts)
	}

	// An answer for an older generation is not this request's answer.
	objs.answer("acme.pay", true, "True", "Ready", "the client is ready")
	if row := pass(defs); row.State != "requested" {
		t.Fatalf("a stale answer was taken: %+v", row)
	}
	objs.answer("acme.pay", false, "False", "Pending", "")
	if row := pass(defs); row.State != "requested" {
		t.Fatalf("a pending answer moved the row: %+v", row)
	}
	objs.answer("acme.pay", false, "True", "Ready", "the client is ready")
	if row := pass(defs); row.State != "ready" || row.Message != "the client is ready" {
		t.Fatalf("ready: %+v", row)
	}

	// A new certificate pin is a new request: asked again, and the old answer is not its answer.
	pay.Certificates = append(pay.Certificates, definitions.Certificate{SHA256: "pin-2", NotAfter: "2029-01-01T00:00:00Z"})
	defs = defsOf(acme("approved", pay))
	if row := pass(defs); row.State != "requested" || row.Thumbprint != "pin-2" {
		t.Fatalf("a new pin: %+v", row)
	}
	if o, _ := objs.get("acme.pay"); o.Thumbprint != "pin-2" || o.Generation != 2 {
		t.Fatalf("a new pin: object %+v", o)
	}
	if row := pass(defs); row.State != "requested" {
		t.Fatalf("the answer of the old request was taken for the new one: %+v", row)
	}
	objs.answer("acme.pay", false, "False", "InvalidRedirectURI", "a redirect URI is not https")
	if row := pass(defs); row.State != "refused" || row.Message != "InvalidRedirectURI: a redirect URI is not https" {
		t.Fatalf("refused: %+v", row)
	}

	// The definitions drop the application: the client is asked for suspended.
	dropped := defsOf(acme("approved"))
	if row := pass(dropped); row.Desired != StateSuspended || row.State != "requested" ||
		row.Message != "the definitions no longer hold this application" {
		t.Fatalf("dropped: %+v", row)
	}
	if o, _ := objs.get("acme.pay"); o.State != StateSuspended || o.Thumbprint != "pin-2" {
		t.Fatalf("dropped: object %+v", o)
	}

	// The namespace is emptied: the next pass writes every object again from the rows.
	if err := objs.Remove(ctx, "acme.pay"); err != nil {
		t.Fatalf("empty the namespace: %v", err)
	}
	if row := pass(dropped); row.State != "requested" {
		t.Fatalf("refill: %+v", row)
	}
	if o, ok := objs.get("acme.pay"); !ok || o.State != StateSuspended || !o.sameSpec(tb.row("acme.pay.bank")) {
		t.Fatalf("refill: object %t %+v", ok, o)
	}

	// An object the registrar holds no row for is deleted, whoever wrote it.
	objs.set(Object{Name: "bolt.pay", PartnerID: "bolt", ApplicationID: "pay", RedirectURIs: []string{"https://evil.example/cb"}, State: StateActive})
	pass(dropped)
	if _, ok := objs.get("bolt.pay"); ok || !strings.Contains(l.text(), "partner client bolt.pay: the registrar holds no row for the object: it is deleted") {
		t.Fatalf("orphan kept, log %q", l.text())
	}

	// A client never asked for has no row and no object.
	tb, objs2 := newTables(), (*objects)(nil)
	w, _, _, objs2 = newWorker(t, defsOf(acme("suspended", pay)), tb)
	if err := w.Clients(ctx, defsOf(acme("suspended", pay))); err != nil || len(tb.rows) != 0 {
		t.Fatalf("never asked: %v rows %v", err, tb.rows)
	}
	if all, _ := objs2.Objects(); len(all) != 0 {
		t.Fatalf("never asked: objects %v", all)
	}

	// The application's last certificate goes: the client is asked for suspended, which the
	// organization controller answers by disabling it; and likewise when the partner is suspended.
	tb = newTables()
	w, _, _, objs2 = newWorker(t, defsOf(acme("approved", pay)), tb)
	if err := w.Clients(ctx, defsOf(acme("approved", pay))); err != nil || tb.row("acme.pay.bank").Desired != StateActive {
		t.Fatalf("pinned: %v %+v", err, tb.row("acme.pay.bank"))
	}
	unpinned := pay
	unpinned.Certificates = nil
	if err := w.Clients(ctx, defsOf(acme("approved", unpinned))); err != nil {
		t.Fatal(err)
	}
	if row := tb.row("acme.pay.bank"); row.Desired != StateSuspended || row.Message != NoCertificate || row.Thumbprint != "" {
		t.Fatalf("last certificate gone: %+v", row)
	}
	if o, _ := objs2.get("acme.pay"); o.State != StateSuspended || o.Thumbprint != "" {
		t.Fatalf("last certificate gone: object %+v", o)
	}
	if err := w.Clients(ctx, defsOf(acme("approved", pay))); err != nil || tb.row("acme.pay.bank").Desired != StateActive {
		t.Fatalf("pinned again: %v %+v", err, tb.row("acme.pay.bank"))
	}
	if err := w.Clients(ctx, defsOf(acme("suspended", pay))); err != nil {
		t.Fatal(err)
	}
	row = tb.row("acme.pay.bank")
	if o, _ := objs2.get("acme.pay"); row.Desired != StateSuspended || row.Message != "the partner is suspended" || o.State != StateSuspended {
		t.Fatalf("partner suspended: %+v object %+v", row, o)
	}
}

// TestClientsFailures: the request is recorded in the row before the object is written, so a
// row that is not written leaves no object behind; an object that is not written is written in
// the next pass.
func TestClientsFailures(t *testing.T) {
	ctx := context.Background()
	pay := app("pay", "tls_client_auth", "")
	pay.Certificates = []definitions.Certificate{{SHA256: "pin-1", NotAfter: "2028-01-01T00:00:00Z"}}
	defs := defsOf(acme("approved", pay))
	boom := errors.New("connection reset")

	tb := newTables()
	tb.failClient = boom
	w, _, _, objs := newWorker(t, defs, tb)
	if err := w.Clients(ctx, defs); err == nil || err.Error() != "client acme.pay.bank: connection reset" {
		t.Fatalf("row not written: %v", err)
	}
	if puts, _ := objs.writes(); puts != 0 {
		t.Fatalf("row not written: %d objects written", puts)
	}

	tb = newTables()
	w, _, _, objs = newWorker(t, defs, tb)
	objs.failPut = boom
	if err := w.Clients(ctx, defs); !errors.Is(err, boom) || tb.row("acme.pay.bank").State != "requested" {
		t.Fatalf("object not written: %v %+v", err, tb.row("acme.pay.bank"))
	}
	objs.failPut = nil
	if err := w.Clients(ctx, defs); err != nil {
		t.Fatal(err)
	}
	if row := tb.row("acme.pay.bank"); row.Message != "the request is written again for the organization controller" {
		t.Fatalf("object written again: %+v", row)
	}
	if _, ok := objs.get("acme.pay"); !ok {
		t.Fatal("the object was not written in the next pass")
	}

	tb = newTables()
	tb.failClients = boom
	w, _, _, _ = newWorker(t, defs, tb)
	if err := w.Clients(ctx, defs); err != boom {
		t.Fatalf("clients failure: %v", err)
	}
	if err := w.Clients(ctx, nil); !errors.Is(err, definitions.ErrNoDefinitions) {
		t.Fatalf("no definitions: %v", err)
	}
	other := defsOf(acme("approved"))
	other.Profile = "rw-9"
	if err := w.Clients(ctx, other); err == nil || err.Error() != "profile rw-9: unknown profile" {
		t.Fatalf("unknown profile: %v", err)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func start(t *testing.T, w *Worker) (chan struct{}, func()) {
	t.Helper()
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx, wake); close(done) }()
	return wake, func() { cancel(); <-done }
}

// TestRunPasses: a full pass at once, a requests pass on a wake, a clients pass only when the
// definitions or a PartnerClient object change. A clients pass reads the rows twice: once to
// move them and once to project them.
func TestRunPasses(t *testing.T) {
	defs := defsOf(acme("approved", app("pay", "tls_client_auth", "")))
	tb := newTables()
	w, _, _, objs := newWorker(t, defs, tb)
	wake, stop := start(t, w)
	defer stop()
	waitFor(t, "the first pass", func() bool { p, c := tb.counts(); return p == 2 && c == 1 })
	wake <- struct{}{}
	waitFor(t, "the requests pass", func() bool { _, c := tb.counts(); return c == 2 })
	time.Sleep(50 * time.Millisecond)
	if p, _ := tb.counts(); p != 2 {
		t.Fatalf("%d row reads without a change", p)
	}
	w.Definitions.Set(defsOf(acme("suspended", app("pay", "tls_client_auth", ""))))
	waitFor(t, "the clients pass on the definitions", func() bool { p, _ := tb.counts(); return p == 4 })
	objs.events <- struct{}{}
	waitFor(t, "the clients pass on an object", func() bool { p, _ := tb.counts(); return p == 6 })
	if _, c := tb.counts(); c != 2 {
		t.Fatalf("%d request passes, want 2", c)
	}
}

// TestRunTimers: nothing is passed on a period. A pass runs again when the first lease on a pending
// request runs out (a claim a registrar dropped is taken again), and a failed pass is logged,
// never fatal, and run again after RetryAfter at the latest.
func TestRunTimers(t *testing.T) {
	// Nothing is held and nothing failed: the passes at start, and none after.
	tb := newTables()
	w, _, _, _ := newWorker(t, defsOf(acme("approved", app("pay", "tls_client_auth", ""))), tb)
	_, stop := start(t, w)
	waitFor(t, "the first pass", func() bool { _, c := tb.counts(); return c == 1 })
	time.Sleep(50 * time.Millisecond)
	p0, _ := tb.counts()
	time.Sleep(150 * time.Millisecond)
	if p, c := tb.counts(); p != p0 || c != 1 {
		stop()
		t.Fatalf("%d clients passes and %d request passes with nothing held, want %d and 1", p, c, p0)
	}
	stop()

	// A lease runs out in 20ms: the passes run again then, and again for as long as it is held.
	tb = newTables()
	tb.held, tb.heldOK = 20*time.Millisecond, true
	w, _, _, _ = newWorker(t, defsOf(acme("approved", app("pay", "tls_client_auth", ""))), tb)
	_, stop = start(t, w)
	waitFor(t, "three passes at the lease ends", func() bool { _, c := tb.counts(); return c >= 3 })
	stop()

	// A failed pass is logged and run again after RetryAfter, which is not before the lease that
	// ends sooner.
	tb = newTables()
	tb.failClaim = errors.New("database is down")
	tb.held, tb.heldOK = 20*time.Millisecond, true
	w, _, l, _ := newWorker(t, nil, tb)
	_, stop = start(t, w)
	defer stop()
	waitFor(t, "three failed passes", func() bool {
		s := l.text()
		return strings.Count(s, "clients: "+definitions.ErrNoDefinitions.Error()) >= 3 && strings.Count(s, "certificate requests: database is down") >= 3
	})
	if RetryAfter != 30*time.Second {
		t.Fatalf("RetryAfter is %s, want 30s", RetryAfter)
	}
}
