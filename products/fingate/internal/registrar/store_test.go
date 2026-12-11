package registrar

// The PostgreSQL tables of the registrar.
//
// The tests that need a database read its address from FINGATE_TEST_DATABASE_URL, for a user that
// may create schemas. Without it they are skipped; the job of the workflow fingate-ci that
// provides a database fails on a skipped test. Every store opened here lives in a schema of its
// own, which the test drops at its end.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
)

// DatabaseEnv names the variable that holds the test database's connection address.
const DatabaseEnv = "FINGATE_TEST_DATABASE_URL"

// schemaURL creates an empty schema and returns the test database's address with that schema as
// its search path. The schema is dropped when the test ends.
func schemaURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv(DatabaseEnv)
	if base == "" {
		t.Skipf("%s is not set: this test needs a PostgreSQL database", DatabaseEnv)
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to %s: %v", DatabaseEnv, err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "fingate_test_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
		_ = admin.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("%s is not an address: %v", DatabaseEnv, err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// clock is a time the test moves by hand.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }

func (c *clock) add(d time.Duration) { c.mu.Lock(); c.at = c.at.Add(d); c.mu.Unlock() }

// fixture is a store in a schema of its own and a plain connection to the same schema.
type fixture struct {
	url   string
	clock *clock
	s     *Store
	db    *pgx.Conn
}

func openStore(t *testing.T) *fixture {
	t.Helper()
	u := schemaURL(t)
	c := &clock{at: time.Date(2026, 3, 1, 10, 0, 0, 123456789, time.FixedZone("x", 4*3600))}
	s, err := Open(context.Background(), u, c.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	db, err := pgx.Connect(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	return &fixture{url: u, clock: c, s: s, db: db}
}

// add inserts a pending request as the portal does and returns its number.
func (f *fixture) add(t *testing.T, partner, app, text string) int64 {
	t.Helper()
	var id int64
	if err := f.db.QueryRow(context.Background(), `INSERT INTO registrar_certificate_requests
		(partner_id, application_id, request) VALUES ($1, $2, $3) RETURNING id`, partner, app, text).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// row is what the portal reads of one request, and the registrar that holds it.
type row struct {
	State, Message, Request, Certificate, Serial, SHA256, ClaimedBy string
	NotAfter, ClaimedUntil, FinishedAt                              *time.Time
}

func (f *fixture) row(t *testing.T, id int64) row {
	t.Helper()
	var r row
	if err := f.db.QueryRow(context.Background(), `SELECT state, message, request, certificate, serial, sha256,
		claimed_by, not_after, claimed_until, finished_at FROM registrar_certificate_requests WHERE id = $1`, id).
		Scan(&r.State, &r.Message, &r.Request, &r.Certificate, &r.Serial, &r.SHA256, &r.ClaimedBy, &r.NotAfter,
			&r.ClaimedUntil, &r.FinishedAt); err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *fixture) claim(t *testing.T) (Request, bool) {
	t.Helper()
	r, ok, err := f.s.Claim(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return r, ok
}

// lost checks that err is the loss of the claim on request id.
func lost(t *testing.T, what string, err error, id int64) {
	t.Helper()
	if !errors.Is(err, ErrClaimLost) || err.Error() != fmt.Sprintf("registrar store: request %d: %s", id, ErrClaimLost) {
		t.Fatalf("%s: %v, want the claim on request %d lost", what, err, id)
	}
}

// dbNow reads the database's clock, the one every lease is measured by.
func (f *fixture) dbNow(t *testing.T) time.Time {
	t.Helper()
	var n time.Time
	if err := f.db.QueryRow(context.Background(), `SELECT now()`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n.UTC()
}

// lease moves the end of the claim r names, and of its signings, to secs seconds after the
// database's now, as the passing of time does, and returns r with that end.
func (f *fixture) lease(t *testing.T, r Request, secs float64) Request {
	t.Helper()
	ctx := context.Background()
	var until time.Time
	if err := f.db.QueryRow(ctx, `UPDATE registrar_certificate_requests SET claimed_until = now() + make_interval(secs => $2)
		WHERE id = $1 RETURNING claimed_until`, r.ID, secs).Scan(&until); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(ctx, `UPDATE registrar_signings SET lease_until = $3 WHERE request_id = $1 AND lease_until = $2`,
		r.ID, r.Until, until); err != nil {
		t.Fatal(err)
	}
	r.Until = until.UTC()
	return r
}

// issue records c on the request r names as the registrar does: the signing begins, its serial
// is committed, then the certificate is recorded.
func issue(s *Store, r Request, c Issued) error {
	ctx := context.Background()
	g, err := s.Begin(ctx, r)
	if err != nil {
		return err
	}
	if err := s.Signed(ctx, g, c.Serial); err != nil {
		return err
	}
	return s.Issue(ctx, r, g, c)
}

// signings lists the signings of one request as state/serial, oldest first.
func (f *fixture) signings(t *testing.T, id int64) string {
	t.Helper()
	rows, err := f.db.Query(context.Background(), `SELECT state || '/' || serial
		FROM registrar_signings WHERE request_id = $1 ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(got, " ")
}

func TestMigrationFiles(t *testing.T) {
	sql := &fstest.MapFile{Data: []byte("SELECT 1;")}
	for _, tc := range []struct {
		name  string
		files []string
		want  string // the names in order, or the start of the error
	}{
		{"shipped", nil, "0001_registrar.sql"},
		{"in order", []string{"0002_b.sql", "0001_a.sql", "0003_c_2.sql"}, "0001_a.sql 0002_b.sql 0003_c_2.sql"},
		{"gap", []string{"0001_a.sql", "0003_c.sql"}, "registrar store: migration 0003_c.sql is not number 0002"},
		{"not from one", []string{"0002_b.sql"}, "registrar store: migration 0002_b.sql is not number 0001"},
		{"twice", []string{"0001_a.sql", "0001_b.sql"}, "registrar store: migration 0001_b.sql is not number 0002"},
		{"three digits", []string{"001_a.sql"}, `registrar store: migration file "001_a.sql" is not named`},
		{"upper case", []string{"0001_A.sql"}, `registrar store: migration file "0001_A.sql" is not named`},
		{"other suffix", []string{"0001_a.sql.bak"}, `registrar store: migration file "0001_a.sql.bak" is not named`},
		{"no name", []string{"0001.sql"}, `registrar store: migration file "0001.sql" is not named`},
		{"no folder", []string{}, "registrar store: open migrations"},
	} {
		var fsys = fstest.MapFS{}
		for _, n := range tc.files {
			fsys["migrations/"+n] = sql
		}
		var got []migrationFile
		var err error
		if tc.files == nil {
			got, err = migrationFiles(migrations)
		} else {
			got, err = migrationFiles(fsys)
		}
		var names []string
		for _, f := range got {
			names = append(names, f.name)
		}
		if err != nil {
			if !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("%s: error %q, want it to start %q", tc.name, err, tc.want)
			}
			continue
		}
		if strings.Join(names, " ") != tc.want {
			t.Errorf("%s: files %v, want %s", tc.name, names, tc.want)
		}
	}
}

func TestOpenRefusesABadAddress(t *testing.T) {
	_, err := Open(context.Background(), "postgres://a b@/x?sslmode=nope", nil)
	if err == nil || !strings.HasPrefix(err.Error(), "registrar store: ") {
		t.Fatalf("error %v", err)
	}
}

// TestStoreMigratesOnce opens the same schema twice: the second Open applies nothing and the
// record holds the one migration, stamped by the store's clock.
func TestStoreMigratesOnce(t *testing.T) {
	f := openStore(t)
	again, err := Open(context.Background(), f.url, func() time.Time { return time.Unix(0, 0) })
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
	if err := f.s.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, err := f.db.Query(context.Background(), `SELECT version, name, applied_at FROM registrar_migrations`)
	if err != nil {
		t.Fatal(err)
	}
	type rec struct {
		V int
		N string
		A time.Time
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[rec])
	if err != nil {
		t.Fatal(err)
	}
	want := f.clock.now().UTC().Truncate(time.Microsecond)
	if len(got) != 1 || got[0].V != 1 || got[0].N != "0001_registrar.sql" || !got[0].A.Equal(want) {
		t.Fatalf("migrations %+v, want one of 0001_registrar.sql at %s", got, want)
	}
}

// TestStoreClients writes clients one at a time as a pass does: each change sees the row as the
// last committed change left it, a change that returns the row unchanged writes nothing, and a
// change the table refuses writes nothing.
func TestStoreClients(t *testing.T) {
	f := openStore(t)
	ctx := context.Background()
	read := func() string {
		t.Helper()
		got, err := f.s.Clients(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range got {
			out = append(out, strings.Join([]string{s.ClientID, s.PartnerID, s.ApplicationID, strings.Join(s.RedirectURIs, ","),
				s.Thumbprint, s.Desired, s.State, s.Message}, "/"))
		}
		return strings.Join(out, " | ")
	}
	version := func(id string) (int64, time.Time) {
		t.Helper()
		var v int64
		var at time.Time
		if err := f.db.QueryRow(ctx, `SELECT version, updated_at FROM registrar_clients WHERE client_id = $1`, id).
			Scan(&v, &at); err != nil {
			t.Fatal(err)
		}
		return v, at
	}
	var seen []ClientRow
	put := func(id string, change func(ClientRow) ClientRow) error {
		return f.s.Client(ctx, id, func(r ClientRow) ClientRow { seen = append(seen, r); return change(r) })
	}
	if err := put("acme.view.bank", func(r ClientRow) ClientRow {
		r.PartnerID, r.ApplicationID, r.Desired, r.State, r.Message = "acme", "view", StateSuspended, "requested", "the partner is suspended"
		return r
	}); err != nil {
		t.Fatal(err)
	}
	if err := put("acme.pay.bank", func(r ClientRow) ClientRow {
		r.PartnerID, r.ApplicationID, r.RedirectURIs, r.Thumbprint = "acme", "pay", []string{"https://pay/cb", "https://pay/b"}, "pin-1"
		r.Desired, r.State, r.Message = StateActive, "requested", "written"
		return r
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || !seen[0].equal(ClientRow{ClientID: "acme.view.bank"}) || !seen[1].equal(ClientRow{ClientID: "acme.pay.bank"}) {
		t.Fatalf("a new client's row %+v, want an empty one", seen)
	}
	if got := read(); got != "acme.pay.bank/acme/pay/https://pay/cb,https://pay/b/pin-1/active/requested/written | "+
		"acme.view.bank/acme/view///suspended/requested/the partner is suspended" {
		t.Fatalf("first pass %s", got)
	}
	f.clock.add(time.Minute)
	seen = nil
	if err := put("acme.pay.bank", func(r ClientRow) ClientRow { r.State, r.Message = "ready", "the client is ready"; return r }); err != nil {
		t.Fatal(err)
	}
	want := ClientRow{ClientID: "acme.pay.bank", PartnerID: "acme", ApplicationID: "pay", RedirectURIs: []string{"https://pay/cb", "https://pay/b"},
		Thumbprint: "pin-1", Desired: StateActive, State: "requested", Message: "written"}
	if len(seen) != 1 || !seen[0].equal(want) {
		t.Fatalf("the change saw %+v, want %+v", seen, want)
	}
	v, at := version("acme.pay.bank")
	if v != 1 || !at.Equal(f.clock.now().UTC().Truncate(time.Microsecond)) {
		t.Fatalf("version %d updated at %s", v, at)
	}
	// A change that returns the row unchanged writes nothing.
	f.clock.add(time.Minute)
	if err := put("acme.pay.bank", func(r ClientRow) ClientRow { return r }); err != nil {
		t.Fatal(err)
	}
	if v2, at2 := version("acme.pay.bank"); v2 != v || !at2.Equal(at) {
		t.Fatalf("an unchanged row was written: version %d at %s", v2, at2)
	}
	// A change the table refuses keeps the row, and adds no client.
	for _, id := range []string{"acme.pay.bank", "cold.pay.bank"} {
		err := put(id, func(r ClientRow) ClientRow { r.Desired, r.State = StateActive, "unknown"; return r })
		if err == nil || !strings.HasPrefix(err.Error(), "registrar store: write the client "+id+": ") {
			t.Fatalf("error %v", err)
		}
	}
	if got := read(); got != "acme.pay.bank/acme/pay/https://pay/cb,https://pay/b/pin-1/active/ready/the client is ready | "+
		"acme.view.bank/acme/view///suspended/requested/the partner is suspended" {
		t.Fatalf("after a refused change %s", got)
	}
	for id, want := range map[string]string{"acme.pay.bank": "ready", "acme.view.bank": "suspended", "cold.pay.bank": ""} {
		if got, err := f.s.State(ctx, id); err != nil || got != want {
			t.Fatalf("state of %s %q %v, want %q", id, got, err, want)
		}
	}
	// No lock is held while the change runs: a row another pass wrote meanwhile, or added, is kept
	// and the late write is refused.
	for _, id := range []string{"acme.pay.bank", "late.pay.bank"} {
		err := put(id, func(r ClientRow) ClientRow {
			if err := f.s.Client(ctx, id, func(o ClientRow) ClientRow {
				o.PartnerID, o.ApplicationID, o.Desired, o.State, o.Message = "x", "y", StateActive, "refused", "other"
				return o
			}); err != nil {
				t.Fatal(err)
			}
			r.Desired, r.State, r.Message = StateActive, "ready", "late"
			return r
		})
		if !errors.Is(err, ErrClientChanged) || err.Error() != "registrar store: client "+id+": "+ErrClientChanged.Error() {
			t.Fatalf("a write over another pass's: %v", err)
		}
		if got, _ := f.s.State(ctx, id); got != "refused" {
			t.Fatalf("state of %s %q after a late write", id, got)
		}
	}
}

// same compares two requests, their lease ends as instants.
func same(a, b Request) bool {
	ok := a.Until.Equal(b.Until)
	a.Until, b.Until = time.Time{}, time.Time{}
	return ok && a == b
}

// TestStoreClaimsOldestFirstWithALease walks the life of three requests: they are claimed oldest
// first, a claimed one is not given again before its lease ends and is given again from its end,
// and an outcome is written only under the claim that holds the request now.
func TestStoreClaimsOldestFirstWithALease(t *testing.T) {
	f := openStore(t)
	ctx := context.Background()
	if _, ok := f.claim(t); ok {
		t.Fatal("an empty table gave a request")
	}
	id1 := f.add(t, "acme", "pay", "csr-1")
	id2 := f.add(t, "acme", "view", "csr-2")
	id3 := f.add(t, "bolt", "pay", "csr-3")
	h := f.s.holder
	var claimed []Request
	for _, want := range []Request{
		{ID: id1, PartnerID: "acme", ApplicationID: "pay", Text: "csr-1", Holder: h},
		{ID: id2, PartnerID: "acme", ApplicationID: "view", Text: "csr-2", Holder: h},
		{ID: id3, PartnerID: "bolt", ApplicationID: "pay", Text: "csr-3", Holder: h},
	} {
		// The lease runs from the database's now, not from the registrar's clock.
		before := f.dbNow(t)
		got, ok := f.claim(t)
		after := f.dbNow(t)
		want.Until = got.Until
		if !ok || !same(got, want) || got.Until.Location() != time.UTC ||
			got.Until.Before(before.Add(Lease)) || got.Until.After(after.Add(Lease)) {
			t.Fatalf("claimed %+v %t between %s and %s, want %+v", got, ok, before, after, want)
		}
		claimed = append(claimed, got)
	}
	r1, r2, r3 := claimed[0], claimed[1], claimed[2]
	if r := f.row(t, id1); r.State != "pending" || r.ClaimedBy != h || r.ClaimedUntil == nil || !r.ClaimedUntil.Equal(r1.Until) || r.FinishedAt != nil {
		t.Fatalf("claimed row %+v", r)
	}
	start := f.dbNow(t)
	if err := f.s.Refuse(ctx, r2, "the partner is suspended", false); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Refuse(ctx, r3, "the request holds a private key", true); err != nil {
		t.Fatal(err)
	}
	if r := f.row(t, id2); r.State != "refused" || r.Message != "the partner is suspended" || r.Request != "csr-2" ||
		r.Certificate != "" || r.ClaimedUntil != nil || r.FinishedAt == nil || r.FinishedAt.Before(start) {
		t.Fatalf("refused row %+v", r)
	}
	if r := f.row(t, id3); r.State != "refused" || r.Request != "" {
		t.Fatalf("refused and erased row %+v", r)
	}
	// With a minute of its lease left by the database's clock the request is held; at its end the
	// claim is lost even to its own registrar, and the request is given again. The registrar's own
	// clock, an hour on, decides nothing.
	f.clock.add(time.Hour)
	r1 = f.lease(t, r1, 60)
	if got, ok := f.claim(t); ok {
		t.Fatalf("claimed %+v before the end of its lease", got)
	}
	r1 = f.lease(t, r1, 0)
	issued := Issued{PEM: "cert", Serial: "02", SHA256: "pin", NotAfter: time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)}
	lost(t, "an issue at the end of the lease", issue(f.s, r1, issued), id1)
	lost(t, "a refusal at the end of the lease", f.s.Refuse(ctx, r1, "late", true), id1)
	if r := f.row(t, id1); r.State != "pending" || r.Certificate != "" || r.Request != "csr-1" || r.FinishedAt != nil {
		t.Fatalf("the row after a lost claim %+v", r)
	}
	again, ok := f.claim(t)
	if !ok || again.ID != id1 || !again.Until.After(r1.Until) {
		t.Fatalf("claimed %+v %t after the lease, want request %d", again, ok, id1)
	}
	lost(t, "an issue under the older claim", issue(f.s, r1, issued), id1)
	at := f.dbNow(t)
	if err := issue(f.s, again, issued); err != nil {
		t.Fatal(err)
	}
	r := f.row(t, id1)
	if r.State != "issued" || r.Message != "" || r.Request != "csr-1" || r.Certificate != "cert" || r.Serial != "02" ||
		r.SHA256 != "pin" || r.NotAfter == nil || !r.NotAfter.Equal(issued.NotAfter) || r.ClaimedUntil != nil ||
		r.FinishedAt == nil || r.FinishedAt.Before(at) {
		t.Fatalf("issued row %+v", r)
	}
	finished := *r.FinishedAt
	// An outcome never replaces another.
	lost(t, "a refusal after the issue", f.s.Refuse(ctx, again, "late", true), id1)
	lost(t, "a second issue", issue(f.s, again, Issued{PEM: "late"}), id1)
	lost(t, "an issue after the refusal", issue(f.s, r2, Issued{PEM: "late"}), id2)
	if r := f.row(t, id1); r.State != "issued" || r.Request != "csr-1" || r.Certificate != "cert" || !r.FinishedAt.Equal(finished) {
		t.Fatalf("issued row after late outcomes %+v", r)
	}
	if r := f.row(t, id2); r.State != "refused" || r.Certificate != "" {
		t.Fatalf("refused row after a late issue %+v", r)
	}
	if got := f.signings(t, id1) + "|" + f.signings(t, id2); got != "issued/02|" {
		t.Fatalf("signings %s, want one, of the recorded certificate", got)
	}
	if got, ok := f.claim(t); ok {
		t.Fatalf("claimed %+v with nothing pending", got)
	}
}

// TestStoreTwoRegistrarsLapsedLease runs two registrars on one database, each with its clock. A
// claims a request and stalls past its lease; B claims it. From then on A can neither sign for the
// request nor refuse it, B's certificate is recorded with the state that says it is issued, and
// no later outcome of either registrar loses it. B's clock is an hour behind A's: only the
// database's clock measures a lease.
func TestStoreTwoRegistrarsLapsedLease(t *testing.T) {
	f := openStore(t)
	ctx := context.Background()
	cb := &clock{at: f.clock.now().Add(-time.Hour)}
	b, err := Open(ctx, f.url, cb.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	if b.holder == f.s.holder || len(b.holder) != 24 {
		t.Fatalf("holder names %q and %q", f.s.holder, b.holder)
	}
	id := f.add(t, "acme", "pay", "csr-1")
	ra, ok := f.claim(t)
	if !ok || ra.ID != id || ra.Holder != f.s.holder {
		t.Fatalf("A claimed %+v %t", ra, ok)
	}
	cb.add(2 * Lease)
	if got, ok, err := b.Claim(ctx); err != nil || ok {
		t.Fatalf("B claimed %+v %t %v while A's lease runs", got, ok, err)
	}
	// A stalls; its lease lapses and B claims the request.
	ra = f.lease(t, ra, 0)
	rb, ok, err := b.Claim(ctx)
	if err != nil || !ok || rb.ID != id || rb.Holder != b.holder || !rb.Until.After(ra.Until) {
		t.Fatalf("B claimed %+v %t %v", rb, ok, err)
	}
	certA := Issued{PEM: "cert-a", Serial: "0a", SHA256: "pin-a", NotAfter: time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)}
	lost(t, "A's issue after its lease", issue(f.s, ra, certA), id)
	lost(t, "A's refusal after its lease", f.s.Refuse(ctx, ra, "late", true), id)
	if r := f.row(t, id); r.State != "pending" || r.Certificate != "" || r.Request != "csr-1" || r.ClaimedBy != b.holder ||
		r.ClaimedUntil == nil || !r.ClaimedUntil.Equal(rb.Until) {
		t.Fatalf("the row after A's late outcomes %+v", r)
	}
	// A's claim under B's name but A's lease is still not B's claim.
	forged := ra
	forged.Holder = b.holder
	lost(t, "an issue under B's name with A's lease", issue(f.s, forged, certA), id)
	if got, ok := f.claim(t); ok {
		t.Fatalf("A claimed %+v back while B holds it", got)
	}
	certB := Issued{PEM: "cert-b", Serial: "0b", SHA256: "pin-b", NotAfter: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)}
	at := f.dbNow(t)
	if err := issue(b, rb, certB); err != nil {
		t.Fatal(err)
	}
	lost(t, "A's issue after B's", issue(f.s, ra, certA), id)
	lost(t, "A's refusal after B's issue", f.s.Refuse(ctx, ra, "late", true), id)
	lost(t, "B's second issue", issue(b, rb, certA), id)
	lost(t, "B's refusal after its issue", b.Refuse(ctx, rb, "late", true), id)
	if r := f.row(t, id); r.State != "issued" || r.Certificate != "cert-b" || r.Serial != "0b" || r.SHA256 != "pin-b" ||
		r.Request != "csr-1" || r.ClaimedUntil != nil || r.FinishedAt == nil || r.FinishedAt.Before(at) {
		t.Fatalf("the issued row %+v", r)
	}
	if got := f.signings(t, id); got != "issued/0b" {
		t.Fatalf("signings %s", got)
	}
}

// TestStoreSigningsAreRecordedOrLeftSigned holds the record of every signing: it begins only while
// more than SignBound of the claim's lease remains by the database's clock; its serial is
// committed before its certificate is recorded, and only that serial's certificate is; a signed
// certificate whose lease ran out before it was recorded stays 'signed', is never recorded on its
// request and is held by no client row, so it is honoured nowhere.
func TestStoreSigningsAreRecordedOrLeftSigned(t *testing.T) {
	f := openStore(t)
	ctx := context.Background()
	id1 := f.add(t, "acme", "pay", "csr-1")
	id2 := f.add(t, "acme", "pay", "csr-2")
	id3 := f.add(t, "acme", "pay", "csr-3")
	r1, _ := f.claim(t)
	r2, _ := f.claim(t)
	r3, _ := f.claim(t)
	begin := func(r Request) (int64, error) { return f.s.Begin(ctx, r) }
	r1 = f.lease(t, r1, SignBound.Seconds())
	_, err := begin(r1)
	lost(t, "a signing with SignBound of the lease left", err, id1)
	r1 = f.lease(t, r1, SignBound.Seconds()+20)
	g1, err := begin(r1)
	if err != nil {
		t.Fatal(err)
	}
	c := Issued{PEM: "cert", Serial: "02", SHA256: "pin", NotAfter: time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)}
	if err := f.s.Issue(ctx, r1, g1, c); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("an issue before its serial was recorded: %v", err)
	}
	if err := f.s.Signed(ctx, g1, "02"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Signed(ctx, g1, "03"); err == nil || err.Error() != fmt.Sprintf("registrar store: signing %d is not open: serial 03 is not recorded", g1) {
		t.Fatalf("a second serial: %v", err)
	}
	if err := f.s.Issue(ctx, r1, g1, Issued{PEM: "other", Serial: "03"}); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("an issue of another serial: %v", err)
	}
	if r := f.row(t, id1); r.State != "pending" || r.Certificate != "" {
		t.Fatalf("the row after refused issues %+v", r)
	}
	r1 = f.lease(t, r1, 0)
	lost(t, "an issue once the lease ran out", f.s.Issue(ctx, r1, g1, c), id1)
	if r := f.row(t, id1); r.State != "pending" || r.Certificate != "" {
		t.Fatalf("the row after its lease ran out %+v", r)
	}
	if err := issue(f.s, r2, Issued{PEM: "cert-2", Serial: "05"}); err != nil {
		t.Fatal(err)
	}
	// A signing the PKI refused is marked refused with its request.
	if _, err := begin(r3); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Refuse(ctx, r3, "the PKI refused it", false); err != nil {
		t.Fatal(err)
	}
	if got := f.signings(t, id1) + "|" + f.signings(t, id2) + "|" + f.signings(t, id3); got != "signed/02|issued/05|refused/" {
		t.Fatalf("signings %s", got)
	}
}

// TestStoreHeld answers how long, by the database's clock, until the first lease on a pending
// request runs out: nothing while no pending request is leased, the nearest lease while one is,
// and nothing again once its outcome is recorded or its lease is past.
func TestStoreHeld(t *testing.T) {
	f := openStore(t)
	ctx := context.Background()
	held := func(what string, want bool) time.Duration {
		t.Helper()
		left, ok, err := f.s.Held(ctx)
		if err != nil || ok != want || (ok && (left <= 0 || left > Lease)) {
			t.Fatalf("%s: held %s %t %v, want %t", what, left, ok, err, want)
		}
		return left
	}
	held("no request", false)
	id1 := f.add(t, "acme", "pay", "csr-1")
	held("a request no one claimed", false)
	r1, _ := f.claim(t)
	held("a claimed request", true)
	f.add(t, "acme", "pay", "csr-2")
	r2, _ := f.claim(t)
	r2 = f.lease(t, r2, 10)
	if left := held("two claimed requests", true); left > 10*time.Second {
		t.Fatalf("held %s, want the nearer lease of 10s", left)
	}
	if err := f.s.Refuse(ctx, r2, "no", false); err != nil {
		t.Fatal(err)
	}
	if left := held("one claimed request left", true); left <= 10*time.Second {
		t.Fatalf("held %s, want the lease of request %d", left, id1)
	}
	f.lease(t, r1, 0)
	held("a lease that is past", false)
}

// TestStoreClaimSkipsALockedRow holds the oldest request locked as a second registrar's claim
// does while it runs: the claim takes the next one instead of waiting.
func TestStoreClaimSkipsALockedRow(t *testing.T) {
	f := openStore(t)
	ctx := context.Background()
	id1 := f.add(t, "acme", "pay", "csr-1")
	id2 := f.add(t, "acme", "pay", "csr-2")
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM registrar_certificate_requests WHERE id = $1 FOR UPDATE`, id1); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	got, ok, err := f.s.Claim(short)
	if err != nil || !ok || got.ID != id2 {
		t.Fatalf("claimed %+v %t %v, want request %d", got, ok, err, id2)
	}
	if _, ok, err := f.s.Claim(short); err != nil || ok {
		t.Fatalf("claimed %t %v with one row locked and one leased", ok, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got, ok := f.claim(t); !ok || got.ID != id1 {
		t.Fatalf("claimed %+v %t once the lock went, want request %d", got, ok, id1)
	}
}

func TestStoreFailsOnAClosedPool(t *testing.T) {
	f := openStore(t)
	ctx := context.Background()
	f.s.Close()
	for what, err := range map[string]error{
		"registrar store: claim a request: ":                     func() error { _, _, err := f.s.Claim(ctx); return err }(),
		"registrar store: record the certificate of request 9: ": f.s.Issue(ctx, Request{ID: 9}, 1, Issued{}),
		"registrar store: refuse request 9: ":                    f.s.Refuse(ctx, Request{ID: 9}, "x", false),
		"registrar store: listen: ":                              f.s.Listen(ctx, make(chan struct{})),
		"registrar store: record the signing of request 9: ":     func() error { _, err := f.s.Begin(ctx, Request{ID: 9}); return err }(),
		"registrar store: record serial 02 of signing 1: ":       f.s.Signed(ctx, 1, "02"),
		"registrar store: find the first lease to run out: ":     func() error { _, _, err := f.s.Held(ctx); return err }(),
		"registrar store: read the state of the client x: ":      func() error { _, err := f.s.State(ctx, "x"); return err }(),
		"registrar store: ":                                      func() error { _, err := f.s.Clients(ctx); return err }(),
	} {
		if err == nil || !strings.HasPrefix(err.Error(), what) {
			t.Errorf("error %v, want it to start %q", err, what)
		}
	}
	called := false
	if err := f.s.Client(ctx, "x", func(r ClientRow) ClientRow { called = true; return r }); err == nil || called {
		t.Errorf("writing a client on a closed store: %v, change called %t", err, called)
	}
}

// TestStoreListenWakes: the listener wakes once as it starts listening, for the requests added
// while nobody listened; then requests are added until it reports one, and it is ended.
func TestStoreListenWakes(t *testing.T) {
	f := openStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wake := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() { done <- f.s.Listen(ctx, wake) }()
	deadline := time.After(10 * time.Second)
	select {
	case <-wake:
	case err := <-done:
		t.Fatalf("listen ended: %v", err)
	case <-deadline:
		t.Fatal("no first wake within 10s")
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for woken := false; !woken; {
		select {
		case <-wake:
			woken = true
		case err := <-done:
			t.Fatalf("listen ended: %v", err)
		case <-tick.C:
			f.add(t, "acme", "pay", "csr")
		case <-deadline:
			t.Fatal("no wake within 10s")
		}
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "registrar store: listen: ") {
			t.Fatalf("listen ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("listen did not end within 10s of its context")
	}
}
