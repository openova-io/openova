// The move of the released children to a replacement parent.
//
// A replacement parent (M, docs/RUNBOOKS.md §2.26) takes over from the
// parent that created it. Of the old parent's children it needs only those
// that are released: a released child keeps a tombstone on its parent (the
// id, the names, the owner, the times and the custody fields, custody.go),
// and with it the parent answers the wipe with 409 released, which leads the
// lifecycle tool to the owner's decommission, and GET /api/v1/deployments/{id}
// with adoptedAt and sovereignFQDN for the console's redirect. Every other
// child is finished on the old parent first: released by its owner, or wiped.
// No OpenTofu state, credential, kubeconfig or token moves.
//
// The old parent is the only party that wrote the records, so only it may
// assert them, and the move is an act of its own sovereign-admin: the records
// are about every customer. POST /api/v1/fleet/move-records on the old
// parent, body {"replacement":"<M's deployment id>"}, reads every record it
// holds and:
//
//	404 (no body)           the session is not the parent's sovereign-admin:
//	                        the answer of a route that does not exist
//	400 bad-body            the body names no deployment id
//	404 unknown-deployment  no deployment of that id
//	409 children-in-custody a child other than M is held or handed over and
//	                        not wiped; children names each, nothing is sent
//	503 no-signer           the old parent has no hand-over signer
//	502 not-moved           M refused the bundle or did not answer
//	200                     M took the bundle: count and ids, nothing else
//
// The bundle is one RS256 token signed with the old parent's hand-over
// signer: audience M's FQDN, kind released-children, of each released child
// only what M reads (MovedRecord), M's own record left out. It goes to
// https://api.<M's FQDN>/api/v1/internal/deployments/import-released, again
// on a connection error or a 5xx, and not again on a 4xx; it is never in the
// answer to the caller nor in a log line.
//
// POST /api/v1/internal/deployments/import-released on M takes the bundle
// without a session. It accepts it only when the signature verifies with the
// public key M was born with, its parent's (the file auth_handover.go reads),
// and never with M's own signer. It refuses the whole bundle, saving nothing,
// for:
//
//	400 bad-body           not {"bundle":"<token>"}
//	401 bad-signature      unsigned, signed by another key, expired, or for
//	                       another audience
//	422 not-a-tombstone    a record that holds more than its tombstone, or
//	                       an id twice
//	422 own-record         a record that names M's own FQDN or a name under it
//	409 held-differently   an id M holds with other content
//	503 no-parent-key      M cannot read its parent's public key
//
// and outside mothership mode the route answers 403 (sovself.MothershipOnly,
// cmd/api). An id M already holds as the same tombstone is accepted again,
// so a second run changes nothing. M saves each tombstone with the release's
// save (CustodyStore.Release) and runs nothing for it, as for any released
// child (handler restoreFromStore). A save that fails leaves the tombstones
// saved before it; the same bundle sent again saves the rest. A child's own
// copy of its record is never accepted.
package lifecycle

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// ReleasedBundleKind is the kind claim of the bundle of released children.
const ReleasedBundleKind = "released-children"

// ImportReleasedPath is the path of the import on the replacement parent.
const ImportReleasedPath = "/api/v1/internal/deployments/import-released"

// statusWiped is the status the wipe leaves on a deployment (handler wipe.go).
const statusWiped = "wiped"

// ErrNoSigner is what Sign returns when the old parent has no hand-over
// signer.
var ErrNoSigner = errors.New("the old parent has no hand-over signer to sign the bundle with")

// ReleasedBundle is the claim set of the bundle.
type ReleasedBundle struct {
	jwt.RegisteredClaims
	Kind    string         `json:"kind"`
	Records []store.Record `json:"records"`
}

// RecordsMove serves both ends of the move.
type RecordsMove struct {
	Store CustodyStore
	Log   *slog.Logger
	Now   func() time.Time // nil: time.Now

	// The old parent's end.

	// Sign signs a claim set with the old parent's hand-over signer; nil when
	// the old parent has none.
	Sign func(jwt.Claims) (string, error)
	// Client posts the bundle; nil: a client with a 30 s timeout.
	Client *http.Client
	// Target is the URL of the import for M's FQDN; nil:
	// https://api.<fqdn> + ImportReleasedPath.
	Target func(fqdn string) string
	// Sleep waits between two attempts; nil: time.Sleep, ended by ctx.
	Sleep func(ctx context.Context, d time.Duration) error
	// Waits are the pauses before each attempt after the first; nil: 2, 4, 8
	// and 16 seconds.
	Waits []time.Duration

	// M's end.

	// OwnFQDN is M's own FQDN.
	OwnFQDN func() string
	// ParentKey reads the public key M was born with, its parent's.
	ParentKey func() (*rsa.PublicKey, error)
}

func (m *RecordsMove) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

func (m *RecordsMove) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

// Unmoved is a child the export does not move, and why.
type Unmoved struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

// Export handles POST /api/v1/fleet/move-records on the old parent, with the
// body {"replacement":"<M's deployment id>"}. It is an act of the parent's own
// sovereign-admin (SovereignAdmin, the gate of the release route): any other
// session, the owner of a deployment included, gets the answer of a route
// that does not exist, before anything is read.
func (m *RecordsMove) Export(w http.ResponseWriter, r *http.Request) {
	if !SovereignAdmin(auth.ClaimsFromContext(r.Context())) {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Replacement string `json:"replacement"`
	}
	d := json.NewDecoder(io.LimitReader(r.Body, 1<<12))
	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil || !deploymentID.MatchString(body.Replacement) || m.Store == nil {
		refuse(w, http.StatusBadRequest, "bad-body", `the body is not {"replacement":"<deployment id>"}`)
		return
	}
	mID := body.Replacement
	target, ok := m.Store.Child(mID)
	if !ok {
		refuse(w, http.StatusNotFound, "unknown-deployment", "no deployment "+mID)
		return
	}
	fqdn := strings.ToLower(strings.TrimSpace(target.Record.Request.SovereignFQDN))
	if fqdn == "" {
		refuse(w, http.StatusConflict, "no-fqdn", "the record of "+mID+" names no FQDN to send the bundle to")
		return
	}
	records, err := m.records()
	if err != nil {
		refuse(w, http.StatusInternalServerError, "records-not-read", err.Error())
		return
	}
	var tombs []store.Record
	var blocked []Unmoved
	for _, rec := range records {
		switch {
		case rec.ID == mID, rec.Status == statusWiped:
		case stateOf(rec) == CustodyReleased && IsTombstone(rec):
			tombs = append(tombs, MovedRecord(rec))
		default:
			blocked = append(blocked, Unmoved{ID: rec.ID, State: stateOf(rec)})
		}
	}
	if len(blocked) > 0 {
		ids := make([]string, 0, len(blocked))
		for _, b := range blocked {
			ids = append(ids, b.ID+" ("+b.State+")")
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "children-in-custody",
			"detail": "the old parent still holds these children: release each by its owner or wipe it, then move again: " +
				strings.Join(ids, ", "),
			"children": blocked,
		})
		return
	}
	if m.Sign == nil {
		refuse(w, http.StatusServiceUnavailable, "no-signer", ErrNoSigner.Error())
		return
	}
	now := m.now()
	token, err := m.Sign(ReleasedBundle{
		RegisteredClaims: jwt.RegisteredClaims{Subject: mID, Audience: jwt.ClaimStrings{fqdn},
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(10 * time.Minute))},
		Kind: ReleasedBundleKind, Records: tombs,
	})
	switch {
	case errors.Is(err, ErrNoSigner):
		refuse(w, http.StatusServiceUnavailable, "no-signer", err.Error())
		return
	case err != nil:
		refuse(w, http.StatusInternalServerError, "not-signed", err.Error())
		return
	}
	url := "https://api." + fqdn + ImportReleasedPath
	if m.Target != nil {
		url = m.Target(fqdn)
	}
	// The bundle is data about other customers: it goes only to M, and the
	// caller gets the count and the ids. No line of the log holds a record.
	status, answer, err := m.post(r.Context(), url, token)
	moved := make([]string, 0, len(tombs))
	for _, t := range tombs {
		moved = append(moved, t.ID)
	}
	if err != nil || status != http.StatusOK {
		var refused struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(answer, &refused)
		detail := fmt.Sprintf("the replacement parent answered %d %s", status, refused.Error)
		if err != nil {
			detail = "the replacement parent did not answer: " + err.Error()
		}
		m.log().Warn("records move: the bundle was not taken", "target", mID, "status", status, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "not-moved", "detail": detail, "status": status})
		return
	}
	m.log().Info("records move: the released children are on the replacement parent", "target", mID, "moved", len(moved))
	writeJSON(w, http.StatusOK, map[string]any{"count": len(moved), "ids": moved})
}

// MovedRecord is what of a tombstone travels to the replacement parent: what
// it reads of a released child. The id and status released (its wipe answers
// 409 released, and after a restart nothing runs for it), the owner's e-mail,
// the FQDN and adoptedAt (GET /api/v1/deployments/{id} for its owner and the
// console's redirect), and releasedAt and the state serial (the shape of a
// tombstone, IsTombstone, which the import checks). The names, the
// Organization's e-mail, its pool domains, the cloud account, the lineage,
// the times and the name servers stay on the old parent.
func MovedRecord(tomb store.Record) store.Record {
	c := tomb.Custody
	return Tombstone(store.Record{ID: tomb.ID, AdoptedAt: tomb.AdoptedAt, OwnerEmail: tomb.OwnerEmail,
		Request: store.RedactedRequest{SovereignFQDN: tomb.Request.SovereignFQDN}}, *c.ReleasedAt, *c.StateSerial, "")
}

// records reads every record the old parent holds: the ids of its record
// directory, each record as the parent holds it in memory, or on disk when
// memory holds none.
func (m *RecordsMove) records() ([]store.Record, error) {
	dir := m.Store.Places().Records
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("the parent's record directory is not configured")
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read the record directory: %w", err)
	}
	var out []store.Record
	for _, e := range entries {
		id, isRecord := strings.CutSuffix(e.Name(), ".json")
		if e.IsDir() || !isRecord || strings.HasPrefix(e.Name(), ".") || !deploymentID.MatchString(id) {
			continue
		}
		if c, ok := m.Store.Child(id); ok {
			out = append(out, c.Record)
			continue
		}
		rec, ok, err := readRecord(dir, id)
		if err != nil {
			return nil, fmt.Errorf("read the record %s: %w", id, err)
		}
		if ok {
			out = append(out, rec)
		}
	}
	return out, nil
}

// post sends the bundle; again on a connection error or a 5xx, after each
// wait, and not again on any other answer.
func (m *RecordsMove) post(ctx context.Context, url, token string) (int, []byte, error) {
	body, err := json.Marshal(map[string]string{"bundle": token})
	if err != nil {
		return 0, nil, err
	}
	client := m.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	waits := m.Waits
	if waits == nil {
		waits = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
	}
	sleep := m.Sleep
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	var status int
	var answer []byte
	for attempt := 0; ; attempt++ {
		status, answer, err = postOnce(ctx, client, url, body)
		if err == nil && status < 500 {
			return status, answer, nil
		}
		if attempt >= len(waits) {
			return status, answer, err
		}
		m.log().Warn("records move: the replacement parent did not take the bundle; sending again",
			"url", url, "attempt", attempt+1, "status", status, "err", err)
		if serr := sleep(ctx, waits[attempt]); serr != nil {
			return status, answer, serr
		}
	}
}

func postOnce(ctx context.Context, client *http.Client, url string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, answer, err
}

// Import handles POST /api/v1/internal/deployments/import-released on M.
func (m *RecordsMove) Import(w http.ResponseWriter, r *http.Request) {
	if m.Store == nil || m.OwnFQDN == nil || m.ParentKey == nil {
		refuse(w, http.StatusServiceUnavailable, "not-configured", "this catalyst-api cannot import records")
		return
	}
	own := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(m.OwnFQDN())), ".")
	if own == "" {
		refuse(w, http.StatusServiceUnavailable, "not-a-sovereign", "this catalyst-api does not know its own FQDN")
		return
	}
	var body struct {
		Bundle string `json:"bundle"`
	}
	d := json.NewDecoder(io.LimitReader(r.Body, 4<<20)) // decoded before the signature is checked: kept small

	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil || strings.TrimSpace(body.Bundle) == "" {
		refuse(w, http.StatusBadRequest, "bad-body", `the body is not {"bundle":"<token>"}`)
		return
	}
	key, err := m.ParentKey()
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "no-parent-key", "the public key of this Sovereign's parent cannot be read: "+err.Error())
		return
	}
	var b ReleasedBundle
	_, err = jwt.NewParser(jwt.WithValidMethods([]string{"RS256"}), jwt.WithAudience(own),
		jwt.WithExpirationRequired(), jwt.WithTimeFunc(m.now)).
		ParseWithClaims(body.Bundle, &b, func(*jwt.Token) (any, error) { return key, nil })
	if err != nil || b.Kind != ReleasedBundleKind {
		refuse(w, http.StatusUnauthorized, "bad-signature", "the bundle is not one this Sovereign's parent signed for it")
		return
	}
	var fresh []store.Record
	var again []string
	seen := map[string]bool{}
	for _, rec := range b.Records {
		switch {
		case !deploymentID.MatchString(rec.ID) || seen[rec.ID] || rec.Status != StatusReleased || !IsTombstone(rec):
			refuse(w, http.StatusUnprocessableEntity, "not-a-tombstone", "the record "+rec.ID+" is not a single tombstone of a released child; nothing is imported")
			return
		case namesOwn(rec.Request.SovereignFQDN, own):
			refuse(w, http.StatusUnprocessableEntity, "own-record", "the record "+rec.ID+" names this Sovereign's own FQDN; nothing is imported")
			return
		}
		seen[rec.ID] = true
		held, ok := m.Store.Child(rec.ID)
		if !ok {
			fresh = append(fresh, rec)
			continue
		}
		held.Record.Custody.CredentialFreedAt = nil // written here after an import (Decommissioned); no bundle carries it
		a, errA := json.Marshal(held.Record)
		c, errC := json.Marshal(rec)
		if errA != nil || errC != nil || !bytes.Equal(a, c) {
			refuse(w, http.StatusConflict, "held-differently", "this Sovereign holds "+rec.ID+" with other content; nothing is imported")
			return
		}
		again = append(again, rec.ID)
	}
	imported := make([]string, 0, len(fresh))
	for _, rec := range fresh {
		if err := m.Store.Release(rec.ID, rec); err != nil {
			m.log().Warn("records move: a tombstone was not saved", "id", rec.ID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "not-saved",
				"detail":   "the tombstone of " + rec.ID + " was not saved: " + err.Error() + "; the same bundle may be sent again",
				"imported": imported})
			return
		}
		imported = append(imported, rec.ID)
	}
	slices.Sort(again)
	m.log().Info("records move: the released children of the old parent are imported", "imported", len(imported), "held", len(again))
	writeJSON(w, http.StatusOK, map[string]any{"imported": imported, "held": again})
}

// namesOwn reports whether fqdn is own (lower case) or a name under it, with
// or without the trailing dot.
func namesOwn(fqdn, own string) bool {
	n := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(fqdn)), ".")
	return n == own || strings.HasSuffix(n, "."+own)
}

// ParentKeyAt reads an RSA public key from path: a PEM block or a JWK, the two
// forms of the parent's key file.
func ParentKeyAt(path string) (*rsa.PublicKey, error) {
	raw, err := fs.ReadFile(os.DirFS(filepath.Dir(path)), filepath.Base(path))
	if err != nil {
		return nil, err
	}
	if key, err := jwt.ParseRSAPublicKeyFromPEM(raw); err == nil {
		return key, nil
	}
	var jwk struct {
		Kty string `json:"kty"`
		N   string `json:"n"`
		E   string `json:"e"`
	}
	if err := json.Unmarshal(raw, &jwk); err != nil || jwk.Kty != "RSA" || jwk.N == "" || jwk.E == "" {
		return nil, fmt.Errorf("%s holds neither a PEM public key nor an RSA JWK", path)
	}
	n, errN := base64.RawURLEncoding.DecodeString(jwk.N)
	e, errE := base64.RawURLEncoding.DecodeString(jwk.E)
	if errN != nil || errE != nil || len(e) == 0 || len(e) > 4 {
		return nil, fmt.Errorf("%s: the JWK's n or e is not base64url", path)
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}, nil
}
