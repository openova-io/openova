package lifecycle_test

// The move of the released children says nothing of a record when it fails:
// on every failure path of the export and of the import, the answer and the
// lines of the log hold ids, never a field of a record (an e-mail, a name, an
// FQDN of a child, a name server) and never the bundle, which is all of them.

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// mvFailingStore is a parent's store without a record directory (noPlaces) or
// whose saves fail (noSave).
type mvFailingStore struct {
	lifecycle.CustodyStore
	noPlaces, noSave bool
}

func (s mvFailingStore) Places() lifecycle.Places {
	if s.noPlaces {
		return lifecycle.Places{}
	}
	return s.CustodyStore.Places()
}

func (s mvFailingStore) Release(id string, tomb store.Record) error {
	if s.noSave {
		return errors.New("the disk is full")
	}
	return s.CustodyStore.Release(id, tomb)
}

// mvHoldsNoRecord fails when text holds a field of the records of these tests
// other than an id, or one of the bundles.
func mvHoldsNoRecord(t *testing.T, where, text string, bundles ...string) {
	t.Helper()
	for _, s := range append([]string{"@", "eyJ", "Org ", "omani.homes", "g1.omani.works", "g2.omani.works", "h1.omani.works",
		"ns1.", "192.0.2.1", mvLineage}, bundles...) {
		if s != "" && strings.Contains(text, s) {
			t.Errorf("%s holds %q of a record: %s", where, s, text)
		}
	}
}

// mvBundleOf is the bundle of a body {"bundle":"<token>"}.
func mvBundleOf(t *testing.T, body string) string {
	t.Helper()
	var b struct{ Bundle string }
	if err := json.Unmarshal([]byte(body), &b); err != nil || b.Bundle == "" {
		t.Fatalf("%q holds no bundle (%v)", body, err)
	}
	return b.Bundle
}

// TestMoveSaysNothingOfARecordWhenItFails: each refusal of the export, and
// each answer 502 when the replacement parent refuses, fails or does not
// answer, holds no record and no bundle, nor does any line of the log; the 502
// is the error, its detail and the status, nothing else.
func TestMoveSaysNothingOfARecordWhenItFails(t *testing.T) {
	s, _ := mvKeys(t)
	full := []store.Record{mvRecord(mvM, mvMFQDN, "ready", true), mvTomb(mvGone, "g1.omani.works"), mvTomb(mvGone2, "g2.omani.works")}
	for _, c := range []struct {
		name      string
		session   *auth.Claims
		body      string
		recs      []store.Record
		noPlaces  bool
		noSigner  bool
		sign      func(jwt.Claims) (string, error)
		answer    int // the replacement parent's answer; 0: it does not answer
		code      int
		refusal   string
		sentFirst bool
	}{
		{name: "a customer", session: mvCustomer, code: http.StatusNotFound},
		{name: "a body with a record", body: `{"replacement":"` + mvM + `","records":[{"ownerEmail":"` + mvOwner + `","sovereignFQDN":"g1.omani.works"}]}`,
			code: http.StatusBadRequest, refusal: "bad-body"},
		{name: "an unknown replacement", recs: full[1:], code: http.StatusNotFound, refusal: "unknown-deployment"},
		{name: "a replacement without a name", recs: append([]store.Record{mvRecord(mvM, "", "ready", true)}, full[1:]...),
			code: http.StatusConflict, refusal: "no-fqdn"},
		{name: "no record directory", noPlaces: true, code: http.StatusInternalServerError, refusal: "records-not-read"},
		{name: "a child in custody", recs: append([]store.Record{mvRecord(mvHeld, "h1.omani.works", "ready", false)}, full...),
			code: http.StatusConflict, refusal: "children-in-custody"},
		{name: "no signer", noSigner: true, code: http.StatusServiceUnavailable, refusal: "no-signer"},
		{name: "a signer without its key", sign: func(jwt.Claims) (string, error) { return "", lifecycle.ErrNoSigner },
			code: http.StatusServiceUnavailable, refusal: "no-signer"},
		{name: "a signature that fails", sign: func(jwt.Claims) (string, error) { return "", errors.New("the key cannot be read") },
			code: http.StatusInternalServerError, refusal: "not-signed"},
		{name: "the replacement parent refuses", answer: http.StatusUnprocessableEntity, code: http.StatusBadGateway, refusal: "not-moved", sentFirst: true},
		{name: "the replacement parent fails", answer: http.StatusServiceUnavailable, code: http.StatusBadGateway, refusal: "not-moved", sentFirst: true},
		{name: "the replacement parent does not answer", code: http.StatusBadGateway, refusal: "not-moved"},
		{name: "the move", answer: http.StatusOK, code: http.StatusOK, sentFirst: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			recs := c.recs
			if recs == nil {
				recs = full
			}
			old, _ := mvParent(t, recs...)
			// The replacement parent answers with what it was sent: the export
			// passes on its error, never its answer.
			var mu sync.Mutex
			var sent []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var b bytes.Buffer
				_, _ = b.ReadFrom(r.Body)
				var posted struct{ Bundle string }
				_ = json.Unmarshal(b.Bytes(), &posted)
				mu.Lock()
				sent = append(sent, posted.Bundle)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.answer)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "not-a-tombstone", "detail": b.String(), "owner": mvOwner})
			}))
			if c.answer == 0 {
				srv.Close()
			} else {
				defer srv.Close()
			}
			var logged bytes.Buffer
			mv := &lifecycle.RecordsMove{Store: handler.Custody(old), Log: slog.New(slog.NewTextHandler(&logged, nil)),
				Sign: s.SignCustomClaims, Client: srv.Client(), Target: func(string) string { return srv.URL },
				Waits: []time.Duration{0, 0}}
			if c.noPlaces {
				mv.Store = mvFailingStore{CustodyStore: mv.Store, noPlaces: true}
			}
			if c.sign != nil {
				mv.Sign = c.sign
			}
			if c.noSigner {
				mv.Sign = nil
			}
			body, session := c.body, c.session
			if body == "" {
				body = `{"replacement":"` + mvM + `"}`
			}
			if session == nil {
				session = mvOperator
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/move-records", strings.NewReader(body))
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, session))
			w := httptest.NewRecorder()
			mv.Export(w, req)

			var answer map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &answer)
			if w.Code != c.code || (c.refusal != "" && answer["error"] != c.refusal) {
				t.Fatalf("%d %s, want %d %s", w.Code, w.Body, c.code, c.refusal)
			}
			mu.Lock()
			bundles := slices.Clone(sent)
			mu.Unlock()
			if c.sentFirst && len(bundles) == 0 {
				t.Fatal("no bundle was sent")
			}
			mvHoldsNoRecord(t, "the answer", w.Body.String(), bundles...)
			mvHoldsNoRecord(t, "the log", logged.String(), bundles...)
			if c.code == http.StatusBadGateway {
				keys := make([]string, 0, len(answer))
				for k := range answer {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				if !slices.Equal(keys, []string{"detail", "error", "status"}) {
					t.Errorf("the 502 holds %v, want the error, its detail and the status: %s", keys, w.Body)
				}
			}
		})
	}
}

// TestImportSaysNothingOfARecordWhenItFails: each refusal of the import, and
// the answer when a tombstone is not saved, holds no record and no bundle, nor
// does any line of the log.
func TestImportSaysNothingOfARecordWhenItFails(t *testing.T) {
	s, keyPath := mvKeys(t)
	foreign, _ := mvKeys(t)
	other := mvTomb(mvGone, "g1.omani.works")
	other.OwnerEmail = "other@omani.homes"
	good := sign(t, s, mvMFQDN, mvTomb(mvGone2, "g2.omani.works"))
	full, err := json.Marshal(mvRecord(mvHeld, "h1.omani.works", "ready", true))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name                           string
		body                           string
		noStore, noFQDN, noKey, noSave bool
		code                           int
		refusal                        string
	}{
		{name: "no store", body: good, noStore: true, code: http.StatusServiceUnavailable, refusal: "not-configured"},
		{name: "no own FQDN", body: good, noFQDN: true, code: http.StatusServiceUnavailable, refusal: "not-a-sovereign"},
		{name: "a body of records", body: `{"records":[` + string(full) + `]}`, code: http.StatusBadRequest, refusal: "bad-body"},
		{name: "no parent key", body: good, noKey: true, code: http.StatusServiceUnavailable, refusal: "no-parent-key"},
		{name: "a foreign signature", body: sign(t, foreign, mvMFQDN, mvTomb(mvGone2, "g2.omani.works")), code: http.StatusUnauthorized, refusal: "bad-signature"},
		{name: "a record that is not a tombstone", body: sign(t, s, mvMFQDN, mvTomb(mvGone2, "g2.omani.works"), mvRecord(mvHeld, "h1.omani.works", "ready", true)),
			code: http.StatusUnprocessableEntity, refusal: "not-a-tombstone"},
		{name: "the replacement parent's own record", body: sign(t, s, mvMFQDN, mvTomb(mvGone2, "g2.omani.works"), mvTomb(mvM, mvMFQDN)),
			code: http.StatusUnprocessableEntity, refusal: "own-record"},
		{name: "another content under a held id", body: sign(t, s, mvMFQDN, other), code: http.StatusConflict, refusal: "held-differently"},
		{name: "a tombstone not saved", body: good, noSave: true, code: http.StatusInternalServerError, refusal: "not-saved"},
		{name: "the import", body: good, code: http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _ := mvParent(t, mvTomb(mvGone, "g1.omani.works"))
			var logged bytes.Buffer
			move := &lifecycle.RecordsMove{Store: handler.Custody(h), Log: slog.New(slog.NewTextHandler(&logged, nil)),
				OwnFQDN:   func() string { return mvMFQDN },
				ParentKey: func() (*rsa.PublicKey, error) { return lifecycle.ParentKeyAt(keyPath) }}
			switch {
			case c.noStore:
				move.Store = nil
			case c.noFQDN:
				move.OwnFQDN = func() string { return "" }
			case c.noKey:
				move.ParentKey = func() (*rsa.PublicKey, error) { return nil, errors.New("the key file is not there") }
			case c.noSave:
				move.Store = mvFailingStore{CustodyStore: move.Store, noSave: true}
			}
			w := httptest.NewRecorder()
			move.Import(w, httptest.NewRequest(http.MethodPost, lifecycle.ImportReleasedPath, strings.NewReader(c.body)))
			var answer struct{ Error string }
			if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != c.code || answer.Error != c.refusal {
				t.Fatalf("%d %s, want %d %s", w.Code, w.Body, c.code, c.refusal)
			}
			var bundles []string
			if strings.Contains(c.body, `"bundle"`) {
				bundles = append(bundles, mvBundleOf(t, c.body))
			}
			mvHoldsNoRecord(t, "the answer", w.Body.String(), bundles...)
			mvHoldsNoRecord(t, "the log", logged.String(), bundles...)
		})
	}
}
