package lifecycle_test

// The move of the released children to a replacement parent
// (records_move.go), end to end over the handler's own store: the old
// parent's export, the bundle it signs, the replacement parent's import, and
// what the replacement parent does with an imported child afterwards. The
// package is lifecycle_test because the handler imports lifecycle.

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/hetzner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sovself"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const (
	mvOwner   = "owner@omani.homes"
	mvM       = "a0a0a0a0a0a0a0a0" // the replacement parent's deployment on the old parent
	mvMFQDN   = "m.omani.works"
	mvGone    = "b1b1b1b1b1b1b1b1" // released
	mvGone2   = "b2b2b2b2b2b2b2b2" // released
	mvWiped   = "c1c1c1c1c1c1c1c1"
	mvHeld    = "d1d1d1d1d1d1d1d1"
	mvHanded  = "d2d2d2d2d2d2d2d2"
	mvFat     = "d3d3d3d3d3d3d3d3" // released, and more than its tombstone
	mvLineage = "3f2b8c1e-5a6d-4e7f-9a0b-1c2d3e4f5a6b"
)

func mvLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// mvRecord is a full record of a child named fqdn.
func mvRecord(id, fqdn, status string, handedOver bool) store.Record {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	rec := store.Record{ID: id, Status: status, StartedAt: at, OwnerEmail: mvOwner,
		Request: store.RedactedRequest{OrgName: "Org " + id, OrgEmail: mvOwner, SovereignFQDN: fqdn},
		Result:  &provisioner.Result{Phase1FinishedAt: &at, NameServers: []provisioner.NameServer{{Name: "ns1." + fqdn + ".", Address: "192.0.2.1", Region: "a"}}},
		Custody: store.Custody{CloudAccount: lifecycle.AccountOwnerHeld, ReleaseTokenHash: "aa"}}
	if handedOver {
		rec.Result.HandoverCompletedAt = &at
	}
	return rec
}

func mvTomb(id, fqdn string) store.Record {
	return lifecycle.Tombstone(mvRecord(id, fqdn, "ready", true), time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC), 7, mvLineage)
}

// mvParent is a handler over a store that holds recs, as after a start.
func mvParent(t *testing.T, recs ...store.Record) (*handler.Handler, *store.Store) {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range recs {
		if err := st.Save(rec); err != nil {
			t.Fatal(err)
		}
	}
	h := handler.NewWithStore(mvLog(), nil, st)
	h.WaitOrphanReleases()
	return h, st
}

// mvKeys is the old parent's hand-over signer and the file of its public key
// that the replacement parent was born with.
func mvKeys(t *testing.T) (*handoverjwt.Signer, string) {
	t.Helper()
	priv, pub, err := handoverjwt.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	s, err := handoverjwt.New(priv, "https://console.old.omani.works", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "public.jwk")
	if err := os.WriteFile(path, pub, 0o600); err != nil {
		t.Fatal(err)
	}
	return s, path
}

// mvReplacement is the replacement parent: its handler, store, the import
// behind sovself's mothership gate, and the number of bundles it was sent.
type mvReplacement struct {
	h     *handler.Handler
	st    *store.Store
	srv   *httptest.Server
	mu    sync.Mutex
	sent  []string
	route http.Handler
}

func newReplacement(t *testing.T, keyPath string, recs ...store.Record) *mvReplacement {
	t.Helper()
	// Outside a cluster the mode follows SOVEREIGN_FQDN: empty is the
	// mothership (sovself).
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	t.Setenv("SOVEREIGN_FQDN", "")
	m := &mvReplacement{}
	m.h, m.st = mvParent(t, recs...)
	move := &lifecycle.RecordsMove{Store: handler.Custody(m.h), Log: mvLog(),
		OwnFQDN:   func() string { return mvMFQDN },
		ParentKey: func() (*rsa.PublicKey, error) { return lifecycle.ParentKeyAt(keyPath) }}
	r := chi.NewRouter()
	r.With(sovself.New(nil, mvLog()).MothershipOnly).Post(lifecycle.ImportReleasedPath, move.Import)
	r.Post("/api/v1/deployments/{id}/wipe", m.h.WipeDeployment)
	r.Get("/api/v1/deployments/{id}", m.h.GetDeployment)
	m.route = r
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == lifecycle.ImportReleasedPath {
			b, _ := io.ReadAll(req.Body)
			m.mu.Lock()
			m.sent = append(m.sent, string(b))
			m.mu.Unlock()
			req.Body = io.NopCloser(bytes.NewReader(b))
		}
		r.ServeHTTP(w, req)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// importBody posts body to the replacement parent's import.
func (m *mvReplacement) importBody(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	m.route.ServeHTTP(w, httptest.NewRequest(http.MethodPost, lifecycle.ImportReleasedPath, strings.NewReader(body)))
	return w
}

func (m *mvReplacement) files(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(m.st.Dir())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// exporter is the old parent's end, sending to the replacement parent.
func exporter(h *handler.Handler, s *handoverjwt.Signer, m *mvReplacement) *lifecycle.RecordsMove {
	return &lifecycle.RecordsMove{Store: handler.Custody(h), Log: mvLog(), Sign: s.SignCustomClaims,
		Client: m.srv.Client(), Target: func(string) string { return m.srv.URL + lifecycle.ImportReleasedPath },
		Waits: []time.Duration{}}
}

// The sessions of the old parent: its own sovereign-admin, and customers,
// one who owns the replacement parent's record and one who owns nothing.
var (
	mvOperator   = &auth.Claims{Email: "admin@omani.works", Tier: "admin", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}
	mvCustomer   = &auth.Claims{Email: mvOwner, Tier: "viewer"}
	mvNoDeployer = &auth.Claims{Email: "someone@omani.rest", Tier: "viewer"}
)

// export calls the export as session (nil: no claims) through gate, the
// route's mothership gate (nil: none).
func export(mv *lifecycle.RecordsMove, session *auth.Claims, gate func(http.Handler) http.Handler) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Post("/api/v1/fleet/move-records", mv.Export)
	var serve http.Handler = r
	if gate != nil {
		serve = gate(r)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/move-records", strings.NewReader(`{"replacement":"`+mvM+`"}`))
	if session != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, session))
		req.Header.Set("X-User-Email", session.Email)
	}
	w := httptest.NewRecorder()
	serve.ServeHTTP(w, req)
	return w
}

// mvFields names each leaf of doc that holds a value: not null, "", 0,
// false, an empty list or object, or the zero time.
func mvFields(prefix string, doc map[string]any) []string {
	var out []string
	for k, v := range doc {
		switch v := v.(type) {
		case map[string]any:
			out = append(out, mvFields(prefix+k+".", v)...)
		case nil, bool:
			if v == true {
				out = append(out, prefix+k)
			}
		case string:
			if v != "" && v != "0001-01-01T00:00:00Z" {
				out = append(out, prefix+k)
			}
		case float64:
			if v != 0 {
				out = append(out, prefix+k)
			}
		case []any:
			if len(v) > 0 {
				out = append(out, prefix+k)
			}
		}
	}
	return out
}

// TestMoveIsTheParentOperatorsAlone: the export answers a customer who owns
// a deployment, a customer who owns none and a request without a session as
// a route that does not exist, and sends nothing; the parent's own
// sovereign-admin moves; outside mothership mode the gate refuses even the
// sovereign-admin.
func TestMoveIsTheParentOperatorsAlone(t *testing.T) {
	s, keyPath := mvKeys(t)
	unknown := httptest.NewRecorder()
	http.NotFound(unknown, httptest.NewRequest(http.MethodPost, "/api/v1/no-such-route", nil))
	for _, c := range []struct {
		name      string
		session   *auth.Claims
		sovereign string
		code      int
	}{
		{"a customer who owns a deployment", mvCustomer, "", http.StatusNotFound},
		{"a customer who owns none", mvNoDeployer, "", http.StatusNotFound},
		{"no session", nil, "", http.StatusNotFound},
		{"mothership mode off", mvOperator, mvMFQDN, http.StatusForbidden},
		{"the parent's sovereign-admin", mvOperator, "", http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newReplacement(t, keyPath)
			old, _ := mvParent(t, mvRecord(mvM, mvMFQDN, "ready", true), mvTomb(mvGone, "g1.omani.works"))
			t.Setenv("SOVEREIGN_FQDN", c.sovereign)
			got := export(exporter(old, s, m), c.session, sovself.New(nil, mvLog()).MothershipOnly)
			if got.Code != c.code {
				t.Fatalf("%d %s, want %d", got.Code, got.Body, c.code)
			}
			switch c.code {
			case http.StatusNotFound:
				if got.Body.String() != unknown.Body.String() || got.Header().Get("Content-Type") != unknown.Header().Get("Content-Type") {
					t.Errorf("the refusal %q (%s) is not the answer of an unknown route %q", got.Body, got.Header().Get("Content-Type"), unknown.Body)
				}
			case http.StatusForbidden:
				if !strings.Contains(got.Body.String(), "not-in-mothership-mode") {
					t.Errorf("outside mothership mode: %s", got.Body)
				}
			}
			if sent := len(m.sent); (c.code == http.StatusOK) != (sent == 1) {
				t.Errorf("%d bundles sent", sent)
			}
		})
	}
}

// TestMoveSendsAgainOnlyAfterAServerError: the export sends again after a
// 5xx, never after a 4xx.
func TestMoveSendsAgainOnlyAfterAServerError(t *testing.T) {
	s, _ := mvKeys(t)
	old, _ := mvParent(t, mvRecord(mvM, mvMFQDN, "ready", true), mvTomb(mvGone, "g1.omani.works"))
	for _, c := range []struct {
		answer, attempts int
	}{{http.StatusUnprocessableEntity, 1}, {http.StatusServiceUnavailable, 3}} {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n.Add(1)
			w.WriteHeader(c.answer)
		}))
		mv := &lifecycle.RecordsMove{Store: handler.Custody(old), Log: mvLog(), Sign: s.SignCustomClaims, Client: srv.Client(),
			Target: func(string) string { return srv.URL }, Waits: []time.Duration{0, 0}}
		got := export(mv, mvOperator, nil)
		srv.Close()
		if got.Code != http.StatusBadGateway || int(n.Load()) != c.attempts {
			t.Errorf("an answer %d: %d after %d attempts, want 502 after %d", c.answer, got.Code, n.Load(), c.attempts)
		}
	}
}

// signClaims is a bundle of one tombstone with the registered claims rc and
// the kind given, signed by s.
func signClaims(t *testing.T, s *handoverjwt.Signer, rc jwt.RegisteredClaims, kind string) string {
	t.Helper()
	tok, err := s.SignCustomClaims(lifecycle.ReleasedBundle{RegisteredClaims: rc, Kind: kind,
		Records: []store.Record{mvTomb(mvGone2, "g2.omani.works")}})
	if err != nil {
		t.Fatal(err)
	}
	return `{"bundle":"` + tok + `"}`
}

// sign is a bundle of recs for audience, signed by s.
func sign(t *testing.T, s *handoverjwt.Signer, audience string, recs ...store.Record) string {
	t.Helper()
	tok, err := s.SignCustomClaims(lifecycle.ReleasedBundle{
		RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{audience},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(5 * time.Minute))},
		Kind: lifecycle.ReleasedBundleKind, Records: recs})
	if err != nil {
		t.Fatal(err)
	}
	return `{"bundle":"` + tok + `"}`
}

// TestMoveRefusesAChildInCustody: a held child and a handed-over child each
// refuse the move with 409 and their id, and nothing is sent.
func TestMoveRefusesAChildInCustody(t *testing.T) {
	s, keyPath := mvKeys(t)
	m := newReplacement(t, keyPath)
	// A released record that holds more than its tombstone is not moved either.
	fat := mvTomb(mvFat, "h3.omani.works")
	fat.Custody.ReleaseTokenHash = "aa"
	old, _ := mvParent(t, mvRecord(mvM, mvMFQDN, "ready", true), mvTomb(mvGone, "g1.omani.works"),
		mvRecord(mvHeld, "h1.omani.works", "ready", false), mvRecord(mvHanded, "h2.omani.works", "ready", true), fat)
	got := export(exporter(old, s, m), mvOperator, nil)
	var body struct {
		Error    string
		Children []lifecycle.Unmoved
	}
	if err := json.Unmarshal(got.Body.Bytes(), &body); err != nil || got.Code != http.StatusConflict || body.Error != "children-in-custody" {
		t.Fatalf("the move with children in custody: %d %s", got.Code, got.Body)
	}
	want := []lifecycle.Unmoved{{ID: mvHeld, State: lifecycle.CustodyHeld}, {ID: mvHanded, State: lifecycle.CustodyHandedOver},
		{ID: mvFat, State: lifecycle.CustodyReleased}}
	if !slices.Equal(body.Children, want) || !strings.Contains(got.Body.String(), mvHeld) || !strings.Contains(got.Body.String(), mvHanded) {
		t.Errorf("the refusal names %+v, want %+v", body.Children, want)
	}
	if len(m.sent) != 0 || len(m.files(t)) != 0 {
		t.Errorf("a refused move sent %d bundles and the replacement parent holds %v", len(m.sent), m.files(t))
	}
}

// TestMoveSendsOnlyTombstonesSigned: the old parent sends the tombstones of
// its released children, without the replacement parent's own record and
// without a wiped child, in one bundle its key signs; the replacement parent
// imports them. Then a wipe of an imported child answers 409 released, its
// owner reads adoptedAt and sovereignFQDN and anyone else gets 404, and after
// a restart nothing runs for it.
func TestMoveSendsOnlyTombstonesSigned(t *testing.T) {
	s, keyPath := mvKeys(t)
	m := newReplacement(t, keyPath)
	wiped := mvRecord(mvWiped, "w1.omani.works", "wiped", false)
	tombs := []store.Record{mvTomb(mvGone, "g1.omani.works"), mvTomb(mvGone2, "g2.omani.works")}
	old, _ := mvParent(t, append(tombs, mvRecord(mvM, mvMFQDN, "ready", true), wiped)...)

	got := export(exporter(old, s, m), mvOperator, nil)
	if got.Code != http.StatusOK {
		t.Fatalf("the move: %d %s", got.Code, got.Body)
	}
	// The answer is the count and the ids, nothing of a record.
	var answer map[string]any
	if err := json.Unmarshal(got.Body.Bytes(), &answer); err != nil || len(answer) != 2 || answer["count"] != float64(2) ||
		fmt.Sprint(answer["ids"]) != fmt.Sprint([]any{mvGone, mvGone2}) || strings.Contains(got.Body.String(), "@") {
		t.Fatalf("the move answers %s, want only the count 2 and the ids", got.Body)
	}

	// The bundle: one, signed with the key the replacement parent holds,
	// for its FQDN, and only the two tombstones.
	if len(m.sent) != 1 {
		t.Fatalf("%d bundles sent, want 1", len(m.sent))
	}
	var sent struct{ Bundle string }
	if err := json.Unmarshal([]byte(m.sent[0]), &sent); err != nil {
		t.Fatal(err)
	}
	key, err := lifecycle.ParentKeyAt(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	var b lifecycle.ReleasedBundle
	if _, err := jwt.ParseWithClaims(sent.Bundle, &b, func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithAudience(mvMFQDN)); err != nil {
		t.Fatalf("the bundle does not verify with the old parent's key: %v", err)
	}
	if len(b.Records) != 2 || b.Kind != lifecycle.ReleasedBundleKind {
		t.Fatalf("the bundle holds %d records of kind %q", len(b.Records), b.Kind)
	}
	// Each record holds exactly what the replacement parent reads.
	want := []string{"adoptedAt", "custody.releasedAt", "custody.stateSerial", "id", "ownerEmail", "request.sovereignFQDN", "status"}
	for i, rec := range b.Records {
		raw, _ := json.Marshal(rec)
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		got := mvFields("", doc)
		slices.Sort(got)
		if !slices.Equal(got, want) || rec.ID != tombs[i].ID || rec.OwnerEmail != mvOwner || !lifecycle.IsTombstone(rec) ||
			rec.Request.SovereignFQDN != tombs[i].Request.SovereignFQDN || !rec.AdoptedAt.Equal(*tombs[i].AdoptedAt) {
			t.Errorf("record %d of the bundle holds %v (%s), want the fields %v of %s", i, got, raw, want, tombs[i].ID)
		}
	}

	// On the replacement parent: the wipe answers released.
	w := httptest.NewRecorder()
	m.route.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/deployments/"+mvGone+"/wipe", strings.NewReader("{}")))
	var refused struct{ Error, Message string }
	if err := json.Unmarshal(w.Body.Bytes(), &refused); err != nil || w.Code != http.StatusConflict ||
		refused.Error != "released" || refused.Message != lifecycle.ReleasedMessage {
		t.Errorf("the wipe of an imported child: %d %s", w.Code, w.Body)
	}
	// The owner reads adoptedAt and sovereignFQDN; another session gets 404.
	for _, c := range []struct {
		session string
		code    int
	}{{mvOwner, http.StatusOK}, {"other@omani.homes", http.StatusNotFound}} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/deployments/"+mvGone, nil)
		req.Header.Set("X-User-Email", c.session)
		w := httptest.NewRecorder()
		m.route.ServeHTTP(w, req)
		var state map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &state)
		if w.Code != c.code {
			t.Errorf("GET as %s: %d %s, want %d", c.session, w.Code, w.Body, c.code)
			continue
		}
		if c.code == http.StatusOK && (state["adoptedAt"] == nil || state["sovereignFQDN"] != "g1.omani.works" || state["status"] != lifecycle.StatusReleased) {
			t.Errorf("the owner reads %s, want adoptedAt, sovereignFQDN g1.omani.works and status released", w.Body)
		}
	}
	// The replacement parent's own note of what is to be removed is no other
	// content: the same bundle is taken again.
	if err := handler.Custody(m.h).Strike(mvGone, store.RemoveHolds); err != nil {
		t.Fatal(err)
	}
	if w := m.importBody(t, m.sent[0]); w.Code != http.StatusOK {
		t.Errorf("the same bundle after the note changed: %d %s", w.Code, w.Body)
	}
	// After a restart the imported child is its tombstone and nothing runs.
	again := handler.NewWithStore(mvLog(), nil, m.st)
	again.WaitOrphanReleases()
	for _, id := range []string{mvGone, mvGone2} {
		child, ok := handler.Custody(again).Child(id)
		if !ok || !lifecycle.IsTombstone(child.Record) || len(child.StandingLoops) > 0 || len(child.Record.Events) > 0 {
			t.Errorf("after a restart %s is %t %+v", id, ok, child)
		}
		if disk, err := m.st.Load(id); err != nil || !lifecycle.IsTombstone(disk) {
			t.Errorf("after a restart the record of %s on disk is not the tombstone: %v", id, err)
		}
	}
}

// TestImportRefuses: the import refuses each bundle below and saves nothing.
func TestImportRefuses(t *testing.T) {
	s, keyPath := mvKeys(t)
	foreign, _ := mvKeys(t)
	held := mvTomb(mvGone, "g1.omani.works")
	other := mvTomb(mvGone, "g1.omani.works")
	other.OwnerEmail = "other@omani.homes"
	fat := mvTomb(mvGone2, "g2.omani.works")
	fat.Custody.ReleaseTokenHash = "aa"
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, lifecycle.ReleasedBundle{
		RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{mvMFQDN}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))},
		Kind:             lifecycle.ReleasedBundleKind, Records: []store.Record{mvTomb(mvGone2, "g2.omani.works")},
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, body, sovereign, error string
		code                         int
	}{
		{"an unsigned bundle", `{"bundle":"` + unsigned + `"}`, "", "bad-signature", http.StatusUnauthorized},
		{"a foreign signature", sign(t, foreign, mvMFQDN, mvTomb(mvGone2, "g2.omani.works")), "", "bad-signature", http.StatusUnauthorized},
		{"another audience", sign(t, s, "n.omani.works", mvTomb(mvGone2, "g2.omani.works")), "", "bad-signature", http.StatusUnauthorized},
		{"a record that is not a tombstone", sign(t, s, mvMFQDN, mvTomb(mvGone2, "g2.omani.works"), mvRecord(mvHeld, "h1.omani.works", "ready", true)), "", "not-a-tombstone", http.StatusUnprocessableEntity},
		{"the replacement parent's own name", sign(t, s, mvMFQDN, mvTomb(mvGone2, "g2.omani.works"), mvTomb(mvM, mvMFQDN)), "", "own-record", http.StatusUnprocessableEntity},
		{"another content under a held id", sign(t, s, mvMFQDN, mvTomb(mvGone2, "g2.omani.works"), other), "", "held-differently", http.StatusConflict},
		{"a call outside mothership mode", sign(t, s, mvMFQDN, mvTomb(mvGone2, "g2.omani.works")), mvMFQDN, "not-in-mothership-mode", http.StatusForbidden},
		{"a released record that holds more than its tombstone", sign(t, s, mvMFQDN, fat), "", "not-a-tombstone", http.StatusUnprocessableEntity},
		{"a name under the replacement parent's own", sign(t, s, mvMFQDN, mvTomb(mvGone2, "console."+mvMFQDN+".")), "", "own-record", http.StatusUnprocessableEntity},
		{"an id twice", sign(t, s, mvMFQDN, mvTomb(mvGone2, "g2.omani.works"), mvTomb(mvGone2, "g2.omani.works")), "", "not-a-tombstone", http.StatusUnprocessableEntity},
		{"no expiry", signClaims(t, s, jwt.RegisteredClaims{Audience: jwt.ClaimStrings{mvMFQDN}}, lifecycle.ReleasedBundleKind), "", "bad-signature", http.StatusUnauthorized},
		{"an expired bundle", signClaims(t, s, jwt.RegisteredClaims{Audience: jwt.ClaimStrings{mvMFQDN}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute))}, lifecycle.ReleasedBundleKind), "", "bad-signature", http.StatusUnauthorized},
		{"another kind", signClaims(t, s, jwt.RegisteredClaims{Audience: jwt.ClaimStrings{mvMFQDN}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))}, "other"), "", "bad-signature", http.StatusUnauthorized},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newReplacement(t, keyPath, held)
			t.Setenv("SOVEREIGN_FQDN", c.sovereign)
			before := m.files(t)
			got := m.importBody(t, c.body)
			var body struct{ Error string }
			if err := json.Unmarshal(got.Body.Bytes(), &body); err != nil || got.Code != c.code || body.Error != c.error {
				t.Fatalf("%d %s, want %d %s", got.Code, got.Body, c.code, c.error)
			}
			if after := m.files(t); !slices.Equal(after, before) {
				t.Errorf("a refused import changed the store: %v, before %v", after, before)
			}
			if _, ok := handler.Custody(m.h).Child(mvGone2); ok {
				t.Error("a refused import holds the new child in memory")
			}
			if child, _ := handler.Custody(m.h).Child(mvGone); child.Record.OwnerEmail != mvOwner {
				t.Errorf("a refused import changed the held child: %+v", child.Record)
			}
		})
	}
}

// TestImportAcceptsTheSameBundleTwice: the second import of a bundle changes
// nothing and answers each id as held.
func TestImportAcceptsTheSameBundleTwice(t *testing.T) {
	s, keyPath := mvKeys(t)
	m := newReplacement(t, keyPath)
	body := sign(t, s, mvMFQDN, mvTomb(mvGone, "g1.omani.works"), mvTomb(mvGone2, "g2.omani.works"))
	var answers []struct{ Imported, Held []string }
	var disk []byte
	for i := range 2 {
		got := m.importBody(t, body)
		var a struct{ Imported, Held []string }
		if err := json.Unmarshal(got.Body.Bytes(), &a); err != nil || got.Code != http.StatusOK {
			t.Fatalf("import %d: %d %s", i+1, got.Code, got.Body)
		}
		answers = append(answers, a)
		raw, err := os.ReadFile(filepath.Join(m.st.Dir(), mvGone+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && !bytes.Equal(raw, disk) {
			t.Error("the second import changed the record on disk")
		}
		disk = raw
	}
	both := []string{mvGone, mvGone2}
	if !slices.Equal(answers[0].Imported, both) || len(answers[0].Held) != 0 || len(answers[1].Imported) != 0 || !slices.Equal(answers[1].Held, both) {
		t.Errorf("the two imports answer %+v", answers)
	}
}

// TestImportAcceptsTheBundleAgainAfterAReport: a child of the bundle was
// reported as decommissioned here in between; its record keeps that.
func TestImportAcceptsTheBundleAgainAfterAReport(t *testing.T) {
	s, keyPath := mvKeys(t)
	m := newReplacement(t, keyPath)
	body := sign(t, s, mvMFQDN, mvTomb(mvGone, "g1.omani.works"))
	if got := m.importBody(t, body); got.Code != http.StatusOK {
		t.Fatalf("%d %s", got.Code, got.Body)
	}
	freed, err := m.st.Load(mvGone)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	freed.Custody.CredentialFreedAt = &at
	if err := handler.Custody(m.h).Release(mvGone, freed); err != nil {
		t.Fatal(err)
	}
	got := m.importBody(t, body)
	kept, err := m.st.Load(mvGone)
	if got.Code != http.StatusOK || err != nil || kept.Custody.CredentialFreedAt == nil {
		t.Errorf("%d %s, the record %+v %v", got.Code, got.Body, kept.Custody, err)
	}
}

// mvZones is a parent's PowerDNS that hosts the zones named.
type mvZones []string

func (z mvZones) ZoneExists(_ context.Context, name string) (bool, error) {
	return slices.Contains(z, name), nil
}
func (mvZones) DeleteZone(context.Context, string) error                    { return nil }
func (mvZones) PatchRRSets(context.Context, string, []powerdns.RRSet) error { return nil }

// TestCreateOfTheWalksChildNeedsNoPoolManager: the request of the child walk
// on the replacement parent (byo, a label inside the parent's own zone) is
// created without a pool manager (the handler has none: a call would fail
// the create), the record holds no reservation, and the delegation finds
// the parent's own zone as the one that encloses the child.
func TestCreateOfTheWalksChildNeedsNoPoolManager(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "")
	t.Setenv("POOL_DOMAIN_MANAGER_URL", "")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	// No folder can be made under /dev/null: the provisioning run of the
	// create fails at its work directory, before any command or cloud call.
	t.Setenv("CATALYST_TOFU_WORKDIR", "/dev/null/records-move-tofu")
	pdm.ResetManagedDomains()
	// The cloud profiles of this repository (Validate reads them), and a
	// cloud API that refuses every call in the process and counts it.
	// The parent has no variables document of its own, as on a cluster
	// without the ConfigMap.
	was, wasTransport, wasVars := provisioner.ProvidersDir, hetzner.Transport, provisioner.OwnVariables
	provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
	var cloudCalls atomic.Int32
	hetzner.Transport = mvRefuse(func() { cloudCalls.Add(1) })
	provisioner.OwnVariables = func(context.Context) (upstream.Variables, bool, error) { return upstream.Variables{}, false, nil }
	t.Cleanup(func() {
		provisioner.ProvidersDir, hetzner.Transport, provisioner.OwnVariables = was, wasTransport, wasVars
	})
	dir, err := os.MkdirTemp("", "records-move-create-")
	if err != nil {
		t.Fatal(err)
	}
	// The test joins the provisioning run of the create before it ends; the
	// directory is removed without a failure all the same.
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	provisioner.SetKeyVault(mvVault{})
	t.Cleanup(func() { provisioner.SetKeyVault(nil) })
	h := handler.NewWithStore(mvLog(), nil, st)
	fqdn := "t60." + mvMFQDN
	body, err := json.Marshal(map[string]any{
		"orgName": "Child walk", "bcpTopology": "single-region", "orgEmail": mvOwner,
		"sovereignDomainMode": "byo", "sovereignSubdomain": "t60", "sovereignFQDN": fqdn,
		"provider": "hetzner", "credentials": map[string]string{"hcloud_token": "hcloud-token-of-the-test", "hcloud_project_id": "proj"},
		"region": "fsn1", "objectStorageRegion": "fsn1", "objectStorageAccessKey": "TESTACCESSKEY1234567",
		"objectStorageSecretKey": "TESTSECRETKEY1234567890123456789012345678",
	})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body))
	h.CreateDeployment(w, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Tier: "owner"})))
	if w.Code != http.StatusCreated {
		t.Fatalf("the create of the walk's child: %d %s", w.Code, w.Body)
	}
	var resp struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.ID == "" {
		t.Fatalf("the create names no deployment: %s", w.Body)
	}
	rec, err := st.Load(resp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.PDMReservationToken != "" || rec.PDMPoolDomain != "" || rec.PDMSubdomain != "" || rec.Request.SovereignFQDN != fqdn {
		t.Errorf("the record holds a reservation or another name: %q %q %q %q", rec.PDMReservationToken, rec.PDMPoolDomain, rec.PDMSubdomain, rec.Request.SovereignFQDN)
	}
	zone, err := provisioner.Delegator{Zones: mvZones{mvMFQDN + ".", "omani.works."}}.ParentZone(context.Background(), fqdn)
	if err != nil || zone != mvMFQDN+"." {
		t.Errorf("the delegation of %s finds the zone %q (%v), want the parent's own %s.", fqdn, zone, err, mvMFQDN)
	}
	// Wait for the provisioning run to END, not for its status to read
	// "failed": the run persists its record after it sets the status, and
	// that persist reads the provisioner's package values the cleanup above
	// restores. The handler joins its provisioning runs (the drain uses the
	// same join), so nothing of the create outlives the test's variables.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if !h.Provisioning.Wait(ctx) {
		t.Fatal("the provisioning run of the create did not end within a minute")
	}
	if c, ok := handler.Custody(h).Child(resp.ID); !ok || c.Record.Status != "failed" {
		t.Fatalf("after its run ended the create's child has the status %q (found %v), want failed at its work directory", c.Record.Status, ok)
	}
	if n := cloudCalls.Load(); n != 0 {
		t.Errorf("the create called the cloud API %d times", n)
	}
}

// mvRefuse is a transport that refuses every request and reports it.
type mvRefuse func()

func (f mvRefuse) RoundTrip(*http.Request) (*http.Response, error) {
	f()
	return nil, errors.New("refused: no cloud call in this test")
}

// mvVault is a secret store that takes every entry; this file reads none back.
type mvVault struct{}

func (mvVault) Seal(context.Context, string, []byte) error { return nil }
func (mvVault) Open(context.Context, string) ([]byte, error) {
	return nil, provisioner.ErrNoKeptKeys
}
func (mvVault) Remove(context.Context, string) error { return nil }
