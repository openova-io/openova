package api

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	ledgerv1 "github.com/openova-io/openova/products/fingate/api/ledger/v1"
	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/gen/events"
	"github.com/openova-io/openova/products/fingate/internal/outbox"
	"github.com/openova-io/openova/products/fingate/internal/sandbox"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

const (
	// wantMedia is the media type the events document gives its JSON answers, written out here
	// rather than taken from the code under test.
	wantMedia  = "application/json; charset=utf-8"
	evScope    = "openid accounts payments fundsconfirmations"
	evBase     = "/open-banking/v4.0"
	evOther    = "other.app.bank"
	evCallback = "https://wallet.acmepay.example/events"
	evType     = "urn:uk:org:openbanking:events:resource-update"
	notReady   = "the event operations are not configured on this installation"
	evFailed   = "the event operation failed"
)

// eventsDefs are the test definitions with the events offered to the wallet, whose key set is at
// jwksURI, and to other.app.bank, whose key set is at otherJWKS.
func eventsDefs(t *testing.T) string {
	t.Helper()
	app := "        products: [accounts]\n"
	d := defs("products: [accounts, payments, events]")
	if n := strings.Count(d, app); n != 2 {
		t.Fatalf("defs holds %d applications where eventsDefs expects 2", n)
	}
	d = strings.Replace(d, app, "        jwksUri: "+jwksURI+"\n        products: [accounts, payments, events]\n", 1)
	return strings.Replace(d, app, "        jwksUri: "+otherJWKS+"\n        products: [accounts, payments, events]\n", 1)
}

// newEvents serves the sandbox with the events released and offered to two partners; it returns
// the key of the second, other.app.bank.
func newEvents(t *testing.T) (*fixture, *rsa.PrivateKey) {
	t.Helper()
	return newEventsOn(t, sandbox.New())
}

// newEventsOn is newEvents on the ledger led.
func newEventsOn(t *testing.T, led ledgerv1.LedgerServer) (*fixture, *rsa.PrivateKey) {
	t.Helper()
	f := newPIS(t, led)
	definitions.Released = []string{"accounts", "payments", "events"}
	f.setDefs(t, eventsDefs(t))
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	f.srv.cfg.PartnerKeys = func(_ context.Context, uri string) ([]byte, error) {
		mu.Lock()
		f.keysAt = append(f.keysAt, uri)
		mu.Unlock()
		if uri == otherJWKS {
			return jwksOf(&k.PublicKey), nil
		}
		return jwks(t), nil
	}
	return f, k
}

// evParty is one partner client calling the event operations.
type evParty struct {
	tok  string
	uri  *url.URL
	sign func(body string) string
}

func walletParty(t *testing.T, f *fixture) evParty {
	return evParty{tok: mint(t, *f.now, map[string]any{"scope": evScope}),
		sign: func(b string) string { return partnerSignature(t, *f.now, b, clientID, trustAnchor, keyID) }}
}

func otherParty(t *testing.T, f *fixture, k *rsa.PrivateKey) evParty {
	return evParty{tok: mint(t, *f.now, map[string]any{"scope": evScope, "client_id": evOther}), uri: otherURI,
		sign: func(b string) string { return signedBy(t, f, k, evOther, b) }}
}

// request is a call of the party; the creation and the change of a subscription carry the party's
// signature over the body.
func (p evParty) request(t *testing.T, f *fixture, method, path, body string) *http.Request {
	t.Helper()
	req := f.request(t, method, evBase+path, p.tok, body)
	if body != "" {
		req.Header.Set("Content-Type", wantMedia)
	}
	if p.uri != nil {
		req.TLS.PeerCertificates[0].URIs = []*url.URL{p.uri}
	}
	if method == http.MethodPut || (method == http.MethodPost && path == "/event-subscriptions") {
		req.Header.Set(SignatureHeader, p.sign(body))
	}
	return req
}

func (p evParty) send(t *testing.T, f *fixture, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.serve(p.request(t, f, method, path, body))
}

func subBody(id, version, callback string, types []string) string {
	data := map[string]any{"Version": version}
	if id != "" {
		data["EventSubscriptionId"] = id
	}
	if callback != "" {
		data["CallbackUrl"] = callback
	}
	if types != nil {
		data["EventTypes"] = types
	}
	b, _ := json.Marshal(map[string]any{"Data": data})
	return string(b)
}

func pollBody(maxEvents int, ack []string, setErrs map[string]any) string {
	m := map[string]any{"maxEvents": maxEvents, "returnImmediately": true}
	if ack != nil {
		m["ack"] = ack
	}
	if setErrs != nil {
		m["setErrs"] = setErrs
	}
	b, _ := json.Marshal(m)
	return string(b)
}

type evOp struct{ method, path, body string }

// evOps are the five event operations, the subscription ones on id.
func evOps(id string) []evOp {
	return []evOp{
		{http.MethodPost, "/event-subscriptions", subBody("", "4.0", evCallback, nil)},
		{http.MethodGet, "/event-subscriptions", ""},
		{http.MethodPut, "/event-subscriptions/" + id, subBody(id, "4.0", evCallback, nil)},
		{http.MethodDelete, "/event-subscriptions/" + id, ""},
		{http.MethodPost, "/events", pollBody(10, nil, nil)},
	}
}

// consentEvent stores an account-access consent of client and authorises it, which appends one
// event of the client to the outbox.
func consentEvent(t *testing.T, f *fixture, client, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.store.Create(ctx, store.Consent{ID: id, Family: consent.AccountAccess, ClientID: client, Request: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Authorise(ctx, id, "cust-1", []string{"acc-1"}); err != nil {
		t.Fatal(err)
	}
}

// sameAnswer fails unless a and b carry the same status, body and headers but for the interaction
// identifier and the signature, which PS256 makes different each time.
func sameAnswer(t *testing.T, what string, a, b *httptest.ResponseRecorder) {
	t.Helper()
	ha, hb := a.Header().Clone(), b.Header().Clone()
	for _, h := range []http.Header{ha, hb} {
		h.Del(InteractionHeader)
		h.Del(SignatureHeader)
	}
	if a.Code != b.Code || a.Body.String() != b.Body.String() || !reflect.DeepEqual(ha, hb) {
		t.Fatalf("%s: the answer is %d %v %q, want %d %v %q", what, a.Code, ha, a.Body.String(), b.Code, hb, b.Body.String())
	}
}

func subscriptionAnswer(t *testing.T, w *httptest.ResponseRecorder) events.OBEventSubscriptionResponse1 {
	t.Helper()
	var out events.OBEventSubscriptionResponse1
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("status %d: %v; body %q", w.Code, err, w.Body.String())
	}
	return out
}

func polled(t *testing.T, w *httptest.ResponseRecorder) events.OBEventPollingResponse1 {
	t.Helper()
	sameStatus(t, w, http.StatusOK)
	if ct := w.Header().Get("Content-Type"); ct != wantMedia {
		t.Fatalf("the poll answers with Content-Type %q, want %q", ct, wantMedia)
	}
	if sig := w.Header().Get(SignatureHeader); sig != "" {
		t.Fatalf("the poll answer is signed (%q); its tokens are", sig)
	}
	var out events.OBEventPollingResponse1
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v; body %q", err, w.Body.String())
	}
	return out
}

// onlyJTI returns the identifier of the one event of a poll answer.
func onlyJTI(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	got := polled(t, w)
	if len(got.Sets) != 1 {
		t.Fatalf("the poll returned %d events, want 1: %q", len(got.Sets), w.Body.String())
	}
	for jti := range got.Sets {
		return jti
	}
	return ""
}

func stored(t *testing.T, f *fixture, client string) []store.Subscription {
	t.Helper()
	subs, err := f.store.Subscriptions(context.Background(), client)
	if err != nil {
		t.Fatal(err)
	}
	return subs
}

func TestEventOperationsIsolatePartners(t *testing.T) {
	f, k := newEvents(t)
	me, them := walletParty(t, f), otherParty(t, f, k)
	const unknown = "sub-00000000000000000000000000000099"
	unknownAnswers := func() (*httptest.ResponseRecorder, *httptest.ResponseRecorder) {
		put := them.send(t, f, http.MethodPut, "/event-subscriptions/"+unknown, subBody(unknown, "4.0", evCallback, nil))
		sameStatus(t, put, http.StatusNotFound)
		del := them.send(t, f, http.MethodDelete, "/event-subscriptions/"+unknown, "")
		sameStatus(t, del, http.StatusNotFound)
		return put, del
	}
	listed := them.send(t, f, http.MethodGet, "/event-subscriptions", "")
	sameStatus(t, listed, http.StatusOK)
	bankSigned(t, f, listed)
	emptyPoll := them.send(t, f, http.MethodPost, "/events", pollBody(10, nil, nil))
	sameStatus(t, emptyPoll, http.StatusOK)
	put, del := unknownAnswers()

	w := me.send(t, f, http.MethodPost, "/event-subscriptions", subBody("", "4.0", evCallback, []string{evType}))
	sameStatus(t, w, http.StatusCreated)
	id := subscriptionAnswer(t, w).Data.EventSubscriptionId
	mine := me.send(t, f, http.MethodGet, "/event-subscriptions", "")
	sameStatus(t, mine, http.StatusOK)
	consentEvent(t, f, clientID, "aac-mine")
	jti := onlyJTI(t, me.send(t, f, http.MethodPost, "/events", pollBody(10, nil, nil)))

	// The other partner sees none of it: each answer is the one it had before, or the one of an
	// unknown subscription.
	sameAnswer(t, "their list", them.send(t, f, http.MethodGet, "/event-subscriptions", ""), listed)
	sameAnswer(t, "their change of mine", them.send(t, f, http.MethodPut, "/event-subscriptions/"+id, subBody(id, "4.0", "https://other.example/steal", nil)), put)
	sameAnswer(t, "their deletion of mine", them.send(t, f, http.MethodDelete, "/event-subscriptions/"+id, ""), del)
	sameAnswer(t, "their poll", them.send(t, f, http.MethodPost, "/events", pollBody(10, nil, nil)), emptyPoll)
	sameAnswer(t, "their ack of my event", them.send(t, f, http.MethodPost, "/events", pollBody(10, []string{jti}, nil)), emptyPoll)
	sameAnswer(t, "their error report on my event", them.send(t, f, http.MethodPost, "/events",
		pollBody(10, nil, map[string]any{jti: map[string]string{"err": "jwtIss", "description": "no"}})), emptyPoll)

	// Their own subscription is theirs alone: it is created beside mine, and mine stays unknown to them.
	w = them.send(t, f, http.MethodPost, "/event-subscriptions", subBody("", "4.0", "https://other.example/events", nil))
	sameStatus(t, w, http.StatusCreated)
	if theirs := subscriptionAnswer(t, w).Data.EventSubscriptionId; theirs == id {
		t.Fatalf("their subscription has my identifier %s", id)
	}
	put, del = unknownAnswers()
	sameAnswer(t, "their change of mine once subscribed", them.send(t, f, http.MethodPut, "/event-subscriptions/"+id, subBody(id, "4.0", "https://other.example/steal", nil)), put)
	sameAnswer(t, "their deletion of mine once subscribed", them.send(t, f, http.MethodDelete, "/event-subscriptions/"+id, ""), del)

	// Mine is untouched and my event is still mine to take.
	again := me.send(t, f, http.MethodGet, "/event-subscriptions", "")
	sameAnswer(t, "my list", again, mine)
	bankSigned(t, f, again)
	if got := onlyJTI(t, me.send(t, f, http.MethodPost, "/events", pollBody(10, nil, nil))); got != jti {
		t.Fatalf("my poll returned %s, want my event %s", got, jti)
	}
	if subs := stored(t, f, clientID); len(subs) != 1 || subs[0].ID != id || subs[0].CallbackURL != evCallback {
		t.Fatalf("my subscriptions are %+v, want %s at %s", subs, id, evCallback)
	}
}

func TestEventSubscriptionLifecycle(t *testing.T) {
	f, _ := newEvents(t)
	me := walletParty(t, f)
	w := me.send(t, f, http.MethodPost, "/event-subscriptions", subBody("", "4.0", evCallback, []string{evType}))
	sameStatus(t, w, http.StatusCreated)
	bankSigned(t, f, w)
	if ct := w.Header().Get("Content-Type"); ct != wantMedia {
		t.Fatalf("the creation answers with Content-Type %q, want %q", ct, wantMedia)
	}
	got := subscriptionAnswer(t, w)
	id := got.Data.EventSubscriptionId
	if !strings.HasPrefix(id, "sub-") || len(id) < 5 {
		t.Fatalf("the subscription identifier is %q", id)
	}
	if got.Data.CallbackUrl == nil || *got.Data.CallbackUrl != evCallback || got.Data.EventTypes == nil ||
		!slices.Equal(*got.Data.EventTypes, []string{evType}) || got.Data.Version != "4.0" {
		t.Fatalf("the answer is %s", w.Body.String())
	}
	if got.Links == nil || got.Links.Self != "https://api.bank.example/open-banking/v4.0/event-subscriptions/"+id {
		t.Fatalf("the answer links %+v", got.Links)
	}
	subs := stored(t, f, clientID)
	if len(subs) != 1 || subs[0].ID != id || subs[0].ClientID != clientID || subs[0].CallbackURL != evCallback ||
		!slices.Equal(subs[0].EventTypes, []string{evType}) || subs[0].Version != "4.0" || !subs[0].CreatedAt.Equal(*f.now) {
		t.Fatalf("the stored subscriptions are %+v", subs)
	}

	// A client has one subscription: a second creation is a conflict and stores nothing.
	w = me.send(t, f, http.MethodPost, "/event-subscriptions", subBody("", "4.0", "https://wallet.acmepay.example/second", nil))
	sameStatus(t, w, http.StatusConflict)
	if w.Body.Len() != 0 {
		t.Fatalf("the conflict carries a body: %q", w.Body.String())
	}
	if subs := stored(t, f, clientID); len(subs) != 1 || subs[0].ID != id || subs[0].CallbackURL != evCallback {
		t.Fatalf("after the conflict the stored subscriptions are %+v", subs)
	}

	// A change replaces the callback, the types and the version.
	w = me.send(t, f, http.MethodPut, "/event-subscriptions/"+id, subBody(id, "3.1", "https://wallet.acmepay.example/v2", nil))
	sameStatus(t, w, http.StatusOK)
	bankSigned(t, f, w)
	if got := subscriptionAnswer(t, w); got.Data.EventSubscriptionId != id || got.Data.Version != "3.1" || got.Data.EventTypes != nil ||
		got.Data.CallbackUrl == nil || *got.Data.CallbackUrl != "https://wallet.acmepay.example/v2" {
		t.Fatalf("the change answers %s", w.Body.String())
	}
	if subs := stored(t, f, clientID); len(subs) != 1 || subs[0].CallbackURL != "https://wallet.acmepay.example/v2" || subs[0].Version != "3.1" || subs[0].EventTypes != nil {
		t.Fatalf("after the change the stored subscriptions are %+v", subs)
	}

	// The deletion leaves an empty list, and a new subscription can be made.
	w = me.send(t, f, http.MethodDelete, "/event-subscriptions/"+id, "")
	sameStatus(t, w, http.StatusNoContent)
	if w.Body.Len() != 0 || w.Header().Get(SignatureHeader) != "" {
		t.Fatalf("the deletion answers %q signed %q", w.Body.String(), w.Header().Get(SignatureHeader))
	}
	w = me.send(t, f, http.MethodGet, "/event-subscriptions", "")
	sameStatus(t, w, http.StatusOK)
	bankSigned(t, f, w)
	want := `{"Data":{"EventSubscription":[]},"Links":{"Self":"https://api.bank.example/open-banking/v4.0/event-subscriptions"},"Meta":{}}`
	if got := strings.TrimSpace(w.Body.String()); got != want {
		t.Fatalf("the list is %s, want %s", got, want)
	}
	w = me.send(t, f, http.MethodDelete, "/event-subscriptions/"+id, "")
	sameStatus(t, w, http.StatusNotFound)
	sameStatus(t, me.send(t, f, http.MethodPost, "/event-subscriptions", subBody("", "4.0", "", nil)), http.StatusCreated)
}

// barrierOutbox holds each subscription until both callers have reached the store.
type barrierOutbox struct {
	*store.Memory
	arrived *sync.WaitGroup
}

func (b barrierOutbox) Subscribe(ctx context.Context, s store.Subscription) (store.Subscription, error) {
	b.arrived.Done()
	b.arrived.Wait()
	return b.Memory.Subscribe(ctx, s)
}

func TestTwoConcurrentSubscriptionsStoreOne(t *testing.T) {
	f, _ := newEvents(t)
	var n atomic.Int64
	f.srv.cfg.NewID = func() string { return fmt.Sprintf("%032d", n.Add(1)) }
	var arrived sync.WaitGroup
	arrived.Add(2)
	f.srv.cfg.Outbox = barrierOutbox{Memory: f.store, arrived: &arrived}
	me := walletParty(t, f)
	reqs := []*http.Request{
		me.request(t, f, http.MethodPost, "/event-subscriptions", subBody("", "4.0", evCallback, nil)),
		me.request(t, f, http.MethodPost, "/event-subscriptions", subBody("", "4.0", "https://wallet.acmepay.example/b", nil)),
	}
	codes := make([]int, len(reqs))
	var done sync.WaitGroup
	for i, req := range reqs {
		done.Add(1)
		go func() {
			defer done.Done()
			w := httptest.NewRecorder()
			f.srv.ServeHTTP(w, req)
			codes[i] = w.Code
		}()
	}
	done.Wait()
	slices.Sort(codes)
	if !slices.Equal(codes, []int{http.StatusCreated, http.StatusConflict}) {
		t.Fatalf("the two creations answered %v, want one 201 and one 409", codes)
	}
	if subs := stored(t, f, clientID); len(subs) != 1 {
		t.Fatalf("the two creations stored %d subscriptions, want 1", len(subs))
	}
}

func TestEventOperationsWaitForTheirDependencies(t *testing.T) {
	unset := map[string]func(f *fixture){
		"Outbox":        func(f *fixture) { f.srv.cfg.Outbox = nil },
		"PartnerKeys":   func(f *fixture) { f.srv.cfg.PartnerKeys = nil },
		"Signer":        func(f *fixture) { f.srv.cfg.Signer = nil },
		"SigningIssuer": func(f *fixture) { f.srv.cfg.SigningIssuer = "" },
		"TrustAnchor":   func(f *fixture) { f.srv.cfg.TrustAnchor = "" },
	}
	for name, drop := range unset {
		t.Run(name, func(t *testing.T) {
			f, _ := newEvents(t)
			drop(f)
			me := walletParty(t, f)
			for _, op := range evOps("sub-1") {
				req := me.request(t, f, op.method, op.path, op.body)
				req.Header.Del("Authorization")
				sameStatus(t, f.serve(req), http.StatusUnauthorized)
				w := me.send(t, f, op.method, op.path, op.body)
				sameStatus(t, w, http.StatusServiceUnavailable)
				if msg := errorMessage(t, w); msg != notReady {
					t.Fatalf("%s %s without %s: %q, want %q", op.method, op.path, name, msg, notReady)
				}
				if sig := w.Header().Get(SignatureHeader); sig != "" {
					t.Fatalf("%s %s without %s: the refusal is signed", op.method, op.path, name)
				}
			}
			if subs := stored(t, f, clientID); len(subs) != 0 {
				t.Fatalf("without %s the store holds %+v", name, subs)
			}
		})
	}
}

// TestEventRefusalOrder pins the order of the refusals of a creation: the token, the definitions,
// the scopes, the dependencies, the signature header, the key set, the body, its members, the store.
func TestEventRefusalOrder(t *testing.T) {
	f, _ := newEvents(t)
	me := walletParty(t, f)
	create := subBody("", "4.0", evCallback, nil)
	unsigned := func() *http.Request {
		req := me.request(t, f, http.MethodPost, "/event-subscriptions", create)
		req.Header.Del(SignatureHeader)
		return req
	}
	f.srv.cfg.Outbox = nil
	f.setDefs(t, pisDefs(t, "        jwksUri: "+jwksURI+"\n"))

	req := unsigned()
	req.Header.Del("Authorization")
	sameStatus(t, f.serve(req), http.StatusUnauthorized)

	w := f.serve(unsigned())
	if w.Code != f.srv.cfg.Profile.NotImplementedStatus || w.Body.Len() != 0 {
		t.Fatalf("events not served: %d %q, want %d and no body", w.Code, w.Body.String(), f.srv.cfg.Profile.NotImplementedStatus)
	}

	f.setDefs(t, eventsDefs(t))
	narrow := me
	narrow.tok = mint(t, *f.now, map[string]any{"scope": "openid"})
	req = narrow.request(t, f, http.MethodPost, "/event-subscriptions", create)
	req.Header.Del(SignatureHeader)
	sameStatus(t, f.serve(req), http.StatusForbidden)

	sameStatus(t, f.serve(unsigned()), http.StatusServiceUnavailable)

	f.srv.cfg.Outbox = f.store
	keys, calls := f.srv.cfg.PartnerKeys, 0
	f.srv.cfg.PartnerKeys = func(context.Context, string) ([]byte, error) {
		calls++
		return nil, errors.New("the key set cannot be read")
	}
	sameStatus(t, f.serve(unsigned()), http.StatusBadRequest)
	if calls != 0 {
		t.Fatalf("an unsigned request fetched the key set %d times", calls)
	}

	w = me.send(t, f, http.MethodPost, "/event-subscriptions", `{"Data":{"Unknown":1}}`)
	sameStatus(t, w, http.StatusInternalServerError)
	if calls != 1 {
		t.Fatalf("the key set was fetched %d times, want 1", calls)
	}

	f.srv.cfg.PartnerKeys = keys
	sameStatus(t, me.send(t, f, http.MethodPost, "/event-subscriptions", create), http.StatusCreated)
	w = me.send(t, f, http.MethodPost, "/event-subscriptions", subBody("", "", evCallback, nil))
	sameStatus(t, w, http.StatusBadRequest)
	if msg := errorMessage(t, w); msg != "Data.Version must have 1 to 10 characters" {
		t.Fatalf("a refused member with a subscription stored: %q", msg)
	}
}

func TestEventKeySetFailuresRefuse(t *testing.T) {
	for name, keys := range map[string]func(context.Context, string) ([]byte, error){
		"unreadable":    func(context.Context, string) ([]byte, error) { return nil, errors.New("connection refused") },
		"not a key set": func(context.Context, string) ([]byte, error) { return []byte("not json"), nil },
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newEvents(t)
			me := walletParty(t, f)
			w := me.send(t, f, http.MethodPost, "/event-subscriptions", subBody("", "4.0", evCallback, nil))
			sameStatus(t, w, http.StatusCreated)
			id := subscriptionAnswer(t, w).Data.EventSubscriptionId
			f.srv.cfg.PartnerKeys = keys
			for _, op := range []evOp{
				{http.MethodPost, "/event-subscriptions", subBody("", "4.0", evCallback, nil)},
				{http.MethodPut, "/event-subscriptions/" + id, subBody(id, "4.0", "https://wallet.acmepay.example/v2", nil)},
			} {
				w := me.send(t, f, op.method, op.path, op.body)
				sameStatus(t, w, http.StatusInternalServerError)
				if msg := errorMessage(t, w); msg != evFailed || w.Header().Get(SignatureHeader) != "" {
					t.Fatalf("%s %s: %q signed %q", op.method, op.path, msg, w.Header().Get(SignatureHeader))
				}
			}
			if subs := stored(t, f, clientID); len(subs) != 1 || subs[0].CallbackURL != evCallback {
				t.Fatalf("after the refusals the stored subscriptions are %+v", subs)
			}
		})
	}
}

func TestEventSubscriptionMembersAreChecked(t *testing.T) {
	refusedCallbacks := []string{"http://wallet.acmepay.example/events", "https://localhost/x", "https://relay.fingate.svc/x", "https://169.254.169.254/x"}
	type check struct{ name, body, want string }
	checks := []check{
		{"empty version", subBody("", "", evCallback, nil), "Data.Version must have 1 to 10 characters"},
		{"long version", subBody("", "12345678901", evCallback, nil), "Data.Version must have 1 to 10 characters"},
		{"no event type", subBody("", "4.0", evCallback, []string{}), "Data.EventTypes names no event type"},
		{"another event type", subBody("", "4.0", evCallback, []string{evType, "urn:uk:org:openbanking:events:consent-authorization-revoked"}),
			`Data.EventTypes names "urn:uk:org:openbanking:events:consent-authorization-revoked"; this bank sends only ` + evType},
	}
	for _, cb := range refusedCallbacks {
		err := outbox.CheckCallback(cb)
		if err == nil {
			t.Fatalf("the outbox accepts %s", cb)
		}
		checks = append(checks, check{"callback " + cb, subBody("", "4.0", cb, nil), "Data.CallbackUrl is refused: " + err.Error()})
	}
	f, _ := newEvents(t)
	me := walletParty(t, f)
	for _, c := range checks {
		w := me.send(t, f, http.MethodPost, "/event-subscriptions", c.body)
		sameStatus(t, w, http.StatusBadRequest)
		if msg := errorMessage(t, w); msg != c.want {
			t.Fatalf("%s: %q, want %q", c.name, msg, c.want)
		}
	}
	if subs := stored(t, f, clientID); len(subs) != 0 {
		t.Fatalf("the refused creations stored %+v", subs)
	}
	w := me.send(t, f, http.MethodPost, "/event-subscriptions", subBody("", "1234567890", "", nil))
	sameStatus(t, w, http.StatusCreated)
	id := subscriptionAnswer(t, w).Data.EventSubscriptionId

	w = me.send(t, f, http.MethodPut, "/event-subscriptions/"+id, subBody("sub-other", "4.0", evCallback, nil))
	sameStatus(t, w, http.StatusBadRequest)
	if msg, want := errorMessage(t, w), `Data.EventSubscriptionId "sub-other" is not the subscription of the path`; msg != want {
		t.Fatalf("a change of another identifier: %q, want %q", msg, want)
	}
	w = me.send(t, f, http.MethodPut, "/event-subscriptions/"+id, subBody(id, "4.0", "https://localhost/x", nil))
	sameStatus(t, w, http.StatusBadRequest)
	if subs := stored(t, f, clientID); len(subs) != 1 || subs[0].Version != "1234567890" || subs[0].CallbackURL != "" {
		t.Fatalf("the refused changes stored %+v", subs)
	}
}

func TestEventPollMembersAreChecked(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	setErr := func(e, d string) map[string]any {
		return map[string]any{"j1": map[string]string{"err": e, "description": d}}
	}
	f, _ := newEvents(t)
	me := walletParty(t, f)
	for _, c := range []struct{ body, want string }{
		{pollBody(-1, nil, nil), "maxEvents -1 is negative"},
		{pollBody(10, []string{""}, nil), "an element of ack must have 1 to 128 characters"},
		{pollBody(10, []string{long(129)}, nil), "an element of ack must have 1 to 128 characters"},
		{pollBody(10, nil, setErr("", "d")), "setErrs.j1.err must have 1 to 40 characters"},
		{pollBody(10, nil, setErr(long(41), "d")), "setErrs.j1.err must have 1 to 40 characters"},
		{pollBody(10, nil, setErr("e", "")), "setErrs.j1.description must have 1 to 256 characters"},
		{pollBody(10, nil, setErr("e", long(257))), "setErrs.j1.description must have 1 to 256 characters"},
	} {
		w := me.send(t, f, http.MethodPost, "/events", c.body)
		sameStatus(t, w, http.StatusBadRequest)
		if msg := errorMessage(t, w); msg != c.want {
			t.Fatalf("%s: %q, want %q", c.body, msg, c.want)
		}
	}
	for _, body := range []string{pollBody(0, []string{long(128)}, setErr(long(40), long(256))), pollBody(store.PollLimit+1, nil, nil)} {
		if got := polled(t, me.send(t, f, http.MethodPost, "/events", body)); len(got.Sets) != 0 || got.MoreAvailable {
			t.Fatalf("%s: %+v", body, got)
		}
	}
}

// recordingOutbox keeps the error reports of the last poll.
type recordingOutbox struct {
	*store.Memory
	setErrs *map[string]string
}

func (r recordingOutbox) Poll(ctx context.Context, clientID string, ack []string, setErrs map[string]string, max int) ([]store.Event, bool, error) {
	*r.setErrs = setErrs
	return r.Memory.Poll(ctx, clientID, ack, setErrs, max)
}

// setClaims verifies the bank's PS256 signature of a security event token and returns its claims.
func setClaims(t *testing.T, set string) map[string]any {
	t.Helper()
	parts := strings.Split(set, ".")
	if len(parts) != 3 {
		t.Fatalf("the token has %d parts: %q", len(parts), set)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPSS(&key(t).PublicKey, crypto.SHA256, digest[:], sig, nil); err != nil {
		t.Fatalf("the bank's signature of the token is refused: %v", err)
	}
	var head, claims map[string]any
	for i, into := range []*map[string]any{&head, &claims} {
		b, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, into); err != nil {
			t.Fatal(err)
		}
	}
	if want := map[string]any{"alg": "PS256", "kid": bankKeyID, "typ": "JWT"}; !reflect.DeepEqual(head, want) {
		t.Fatalf("the token header is %v, want %v", head, want)
	}
	return claims
}

func TestEventPollReturnsSignedEventTokens(t *testing.T) {
	f, _ := newEvents(t)
	me := walletParty(t, f)
	consentEvent(t, f, clientID, "aac-1")
	got := polled(t, me.send(t, f, http.MethodPost, "/events", pollBody(10, nil, nil)))
	if len(got.Sets) != 1 || got.MoreAvailable {
		t.Fatalf("the poll is %+v, want one event", got)
	}
	link := "https://api.bank.example/open-banking/v4.0/aisp/account-access-consents/aac-1"
	for jti, set := range got.Sets {
		want := map[string]any{
			"iss": "bank.example", "iat": float64(f.now.Unix()), "jti": jti, "aud": "acme-pay.wallet.bank",
			"sub": link, "txn": jti, "toe": float64(f.now.Unix()),
			"events": map[string]any{"urn:uk:org:openbanking:events:resource-update": map[string]any{"subject": map[string]any{
				"subject_type":                  "http://openbanking.org.uk/rid_http://openbanking.org.uk/rty",
				"http://openbanking.org.uk/rid": "aac-1",
				"http://openbanking.org.uk/rty": "account-access-consent",
				"http://openbanking.org.uk/rlk": []any{map[string]any{"version": "v4.0", "link": link}},
			}}},
		}
		if claims := setClaims(t, set); !reflect.DeepEqual(claims, want) {
			t.Fatalf("the token claims are %v, want %v", claims, want)
		}
		// An acknowledged event is not returned again.
		if again := polled(t, me.send(t, f, http.MethodPost, "/events", pollBody(10, []string{jti}, nil))); len(again.Sets) != 0 {
			t.Fatalf("the acknowledged event came back: %+v", again)
		}
	}
	if again := polled(t, me.send(t, f, http.MethodPost, "/events", pollBody(10, nil, nil))); len(again.Sets) != 0 || again.MoreAvailable {
		t.Fatalf("after the acknowledgement the poll is %+v", again)
	}

	// maxEvents bounds the answer and says more are waiting.
	consentEvent(t, f, clientID, "aac-2")
	consentEvent(t, f, clientID, "aac-3")
	first := polled(t, me.send(t, f, http.MethodPost, "/events", pollBody(1, nil, nil)))
	if len(first.Sets) != 1 || !first.MoreAvailable {
		t.Fatalf("a poll of 1 of 2 events is %+v", first)
	}

	// An error report reaches the store as "err: description" and settles the event.
	var seen map[string]string
	f.srv.cfg.Outbox = recordingOutbox{Memory: f.store, setErrs: &seen}
	var jti string
	for j := range first.Sets {
		jti = j
	}
	polled(t, me.send(t, f, http.MethodPost, "/events", pollBody(0, nil, map[string]any{jti: map[string]string{"err": "jwtIss", "description": "the issuer is unknown"}})))
	if want := map[string]string{jti: "jwtIss: the issuer is unknown"}; !reflect.DeepEqual(seen, want) {
		t.Fatalf("the store got the reports %v, want %v", seen, want)
	}
	if last := polled(t, me.send(t, f, http.MethodPost, "/events", pollBody(10, nil, nil))); len(last.Sets) != 1 || last.Sets[jti] != "" || last.MoreAvailable {
		t.Fatalf("after the report the poll is %+v, want the other event only", last)
	}
}

func TestEventDocumentConformance(t *testing.T) {
	f, _ := newEvents(t)
	doc := loadDocument(t, "events-openapi.yaml")
	me := walletParty(t, f)
	const subs, one = "/event-subscriptions", "/event-subscriptions/{EventSubscriptionId}"
	w := doc.exchange(f, http.MethodPost, subs, nil, me.request(t, f, http.MethodPost, subs, subBody("", "4.0", evCallback, []string{evType})), true)
	sameStatus(t, w, http.StatusCreated)
	id := subscriptionAnswer(t, w).Data.EventSubscriptionId
	params := map[string]string{"EventSubscriptionId": id}
	sameStatus(t, doc.exchange(f, http.MethodGet, subs, nil, me.request(t, f, http.MethodGet, subs, ""), true), http.StatusOK)
	sameStatus(t, doc.exchange(f, http.MethodPut, one, params, me.request(t, f, http.MethodPut, subs+"/"+id, subBody(id, "4.0", evCallback, nil)), true), http.StatusOK)
	consentEvent(t, f, clientID, "aac-1")
	sameStatus(t, doc.exchange(f, http.MethodPost, "/events", nil, me.request(t, f, http.MethodPost, "/events", pollBody(10, nil, nil)), true), http.StatusOK)

	sameStatus(t, doc.exchange(f, http.MethodPost, subs, nil, me.request(t, f, http.MethodPost, subs, subBody("", "4.0", evCallback, nil)), true), http.StatusConflict)
	sameStatus(t, doc.exchange(f, http.MethodPost, subs, nil, me.request(t, f, http.MethodPost, subs, subBody("", "", evCallback, nil)), false), http.StatusBadRequest)
	sameStatus(t, doc.exchange(f, http.MethodPost, "/events", nil, me.request(t, f, http.MethodPost, "/events", pollBody(-1, nil, nil)), false), http.StatusBadRequest)
	narrow := me
	narrow.tok = mint(t, *f.now, map[string]any{"scope": "openid"})
	sameStatus(t, doc.exchange(f, http.MethodGet, subs, nil, narrow.request(t, f, http.MethodGet, subs, ""), false), http.StatusForbidden)
	req := me.request(t, f, http.MethodGet, subs, "")
	req.Header.Del("Authorization")
	sameStatus(t, doc.exchange(f, http.MethodGet, subs, nil, req, false), http.StatusUnauthorized)
	sameStatus(t, doc.exchange(f, http.MethodDelete, one, params, me.request(t, f, http.MethodDelete, subs+"/"+id, ""), true), http.StatusNoContent)
	unknown := map[string]string{"EventSubscriptionId": id}
	sameStatus(t, doc.exchange(f, http.MethodDelete, one, unknown, me.request(t, f, http.MethodDelete, subs+"/"+id, ""), true), http.StatusNotFound)
}
