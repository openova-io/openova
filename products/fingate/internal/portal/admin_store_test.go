package portal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/profile"
	"github.com/openova-io/openova/products/fingate/internal/registrar"
	"github.com/openova-io/openova/products/fingate/internal/registrar/registrartest"
)

// adminStore is a store on an empty schema with the registrar's tables, and a connection to the
// same schema for what other writers do.
func adminStore(t *testing.T, clock *time.Time) (*Store, *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	address := schemaURL(t)
	reg, err := registrar.Open(ctx, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)
	s, err := Open(ctx, address, func() time.Time { return *clock })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	conn, err := pgx.Connect(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return s, conn
}

func TestStoreDecidesOnce(t *testing.T) {
	ctx := context.Background()
	clock := at
	s, conn := adminStore(t, &clock)
	one := good(t)
	other := good(t)
	other.Application.ID = "ledger"
	// The route stores a submission as its checks trimmed it.
	if broken := append(one.Check(at), other.Check(at)...); len(broken) != 0 {
		t.Fatal(broken)
	}
	first, err := s.Create(ctx, "user-1", one)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Create(ctx, "user-2", other)
	if err != nil {
		t.Fatal(err)
	}

	// Eight admins decide the first request at once, half approving and half declining: one
	// decision is recorded; the admins who chose the same are told it holds, the others are told
	// the state it holds.
	clock = at.Add(time.Hour)
	var wg sync.WaitGroup
	answers := make([]error, 8)
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			state := map[bool]string{true: "approved", false: "declined"}[i%2 == 0]
			answers[i] = s.Decide(ctx, first.ID, state, "admin-"+strconv.Itoa(i))
		}()
	}
	wg.Wait()
	var held, by string
	var decidedAt time.Time
	if err := conn.QueryRow(ctx, `SELECT state, decided_by, decided_at FROM onboarding_request WHERE id = $1`, first.ID).
		Scan(&held, &by, &decidedAt); err != nil {
		t.Fatal(err)
	}
	if held != "approved" && held != "declined" || !decidedAt.Equal(at.Add(time.Hour)) {
		t.Fatalf("held %s, decided at %v", held, decidedAt)
	}
	for i, err := range answers {
		chose := map[bool]string{true: "approved", false: "declined"}[i%2 == 0]
		var se *StateError
		switch {
		case chose == held && err != nil:
			t.Errorf("admin-%d chose %s as recorded and was told %v", i, chose, err)
		case chose != held && (!errors.As(err, &se) || se.State != held):
			t.Errorf("admin-%d chose %s against the recorded %s and was told %v", i, chose, held, err)
		}
		if by == "admin-"+strconv.Itoa(i) && chose != held {
			t.Errorf("the recorded decider %s chose %s", by, chose)
		}
	}

	// Deciding again keeps the first decider and time; the other state is refused; an unknown
	// request is unknown.
	clock = at.Add(2 * time.Hour)
	if err := s.Decide(ctx, first.ID, held, "admin-9"); err != nil {
		t.Fatalf("the same decision again = %v", err)
	}
	opposite := map[string]string{"approved": "declined", "declined": "approved"}[held]
	var se *StateError
	if err := s.Decide(ctx, first.ID, opposite, "admin-9"); !errors.As(err, &se) || se.State != held {
		t.Fatalf("the other decision = %v, want the state %s", err, held)
	}
	if err := s.Decide(ctx, second.ID+1000, "approved", "admin-9"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("an unknown request = %v", err)
	}
	if err := s.Decide(ctx, second.ID, "approved", "admin-9"); err != nil {
		t.Fatal(err)
	}

	all, err := s.All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].ID != second.ID || all[1].ID != first.ID {
		t.Fatalf("all = %+v, want both requests, newest first", all)
	}
	if all[0].SubmittedBy != "user-2" || all[0].DecidedBy != "admin-9" || all[0].State != "approved" ||
		all[0].DecidedAt == nil || !all[0].DecidedAt.Equal(at.Add(2*time.Hour)) || all[0].Registrar == nil {
		t.Fatalf("the second request = %+v", all[0])
	}
	if all[1].SubmittedBy != "user-1" || all[1].DecidedBy != by || all[1].State != held ||
		!all[1].DecidedAt.Equal(at.Add(time.Hour)) || (all[1].Registrar != nil) != (held == "approved") {
		t.Fatalf("the first request = %+v, want %s by %s", all[1], held, by)
	}
	var stored Submission
	if err := json.Unmarshal(all[0].Application, &stored); err != nil || stored.Application.ID != "ledger" || stored.LegalName != other.LegalName {
		t.Fatalf("the stored submission = %+v, %v", stored, err)
	}

	// A registrar that issued the certificate is read with the request.
	if _, err := conn.Exec(ctx, `INSERT INTO registrar_certificate_requests (partner_id, application_id, request, state, certificate)
		VALUES ('acme', 'ledger', 'csr', 'issued', 'PEM')`); err != nil {
		t.Fatal(err)
	}
	if all, err = s.All(ctx); err != nil || all[0].Registrar.Certificate != "issued" || all[0].Registrar.CertificatePEM != "PEM" {
		t.Fatalf("after the registrar issued: %+v, %v", all[0].Registrar, err)
	}
}

// TestApprovalFilesTheCertificateRequest runs the portal's store and the registrar on one
// database: an approval files the certificate request once, in the transaction of the decision,
// and the registrar signs it for a client that is ready. A decline and a submission with a
// certificate of its own file nothing.
func TestApprovalFilesTheCertificateRequest(t *testing.T) {
	ctx := context.Background()
	address := schemaURL(t)
	reg, err := registrar.Open(ctx, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)
	s, err := Open(ctx, address, func() time.Time { return at })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	conn, err := pgx.Connect(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	filed := func() (n int) {
		t.Helper()
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM registrar_certificate_requests`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	submit := func(change func(*Submission)) (Submission, int64) {
		t.Helper()
		sub := good(t)
		change(&sub)
		if broken := sub.Check(at); len(broken) != 0 {
			t.Fatal(broken)
		}
		r, err := s.Create(ctx, "user-1", sub)
		if err != nil {
			t.Fatal(err)
		}
		return sub, r.ID
	}

	_, declined := submit(func(*Submission) {})
	if err := s.Decide(ctx, declined, "declined", "admin-1"); err != nil {
		t.Fatal(err)
	}
	_, own := submit(func(sub *Submission) {
		sub.Application.CertificateRequest = ""
		sub.Application.Certificate, _ = certificate(t, at.Add(365*24*time.Hour))
	})
	if err := s.Decide(ctx, own, "approved", "admin-1"); err != nil {
		t.Fatal(err)
	}
	if n := filed(); n != 0 {
		t.Fatalf("a decline and a certificate of its own filed %d certificate request(s)", n)
	}

	// While the certificate request cannot be filed, the request is not approved either.
	sub, id := submit(func(*Submission) {})
	if _, err := conn.Exec(ctx, `ALTER TABLE registrar_certificate_requests RENAME TO away`); err != nil {
		t.Fatal(err)
	}
	if err := s.Decide(ctx, id, "approved", "admin-1"); err == nil {
		t.Fatal("an approval whose certificate request is not filed was recorded")
	}
	var state string
	if err := conn.QueryRow(ctx, `SELECT state FROM onboarding_request WHERE id = $1`, id).Scan(&state); err != nil || state != "submitted" {
		t.Fatalf("after the failed approval the request is %q, %v", state, err)
	}
	if _, err := conn.Exec(ctx, `ALTER TABLE away RENAME TO registrar_certificate_requests`); err != nil {
		t.Fatal(err)
	}

	// Four admins approve at once: one row, pending, of the partner's application.
	var wg sync.WaitGroup
	answers := make([]error, 4)
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = s.Decide(ctx, id, "approved", "admin-"+strconv.Itoa(i))
		}()
	}
	wg.Wait()
	if err := errors.Join(answers...); err != nil {
		t.Fatal(err)
	}
	if n := filed(); n != 1 {
		t.Fatalf("one approval filed %d certificate requests, want 1", n)
	}
	var partner, application, text string
	if err := conn.QueryRow(ctx, `SELECT partner_id, application_id, request, state FROM registrar_certificate_requests`).
		Scan(&partner, &application, &text, &state); err != nil {
		t.Fatal(err)
	}
	if partner != "acme" || application != "payroll" || state != "pending" || text != sub.Application.CertificateRequest {
		t.Fatalf("filed %s.%s %s %q", partner, application, state, text)
	}

	// The registrar signs the filed row once the definitions hold the application and its client
	// is ready, and the portal shows the certificate.
	const namespace, role, jwt = "org-acme", "fingate-registrar", "sa-token"
	if _, err := conn.Exec(ctx, `INSERT INTO registrar_clients (client_id, partner_id, application_id, redirect_uris, desired, state, message, updated_at)
		VALUES ($1, 'acme', 'payroll', '{}', 'active', 'ready', '', now())`, registrar.ClientID(namespace, "acme", "payroll")); err != nil {
		t.Fatal(err)
	}
	bao := registrartest.NewBao(t, false, role, jwt, namespace)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(jwt), 0o600); err != nil {
		t.Fatal(err)
	}
	holder := &definitions.Holder{}
	holder.Set(&definitions.Definitions{Profile: "rw-4.0.0", Partners: []definitions.Partner{{ID: "acme", State: "approved",
		Applications: []definitions.Application{{ID: "payroll", ClientAuth: "tls_client_auth"}}}}})
	w := &registrar.Worker{Definitions: holder, Namespace: namespace, Tables: reg, Logf: t.Logf,
		Security: func(string) (profile.Security, error) {
			return profile.Security{ClientAuth: []string{"tls_client_auth"}, SigningAlgorithms: []string{"PS256"}}, nil
		},
		PKI: &registrar.PKI{Namespace: namespace, TTL: "2h",
			OpenBao: &registrar.OpenBao{URL: bao.URL, Role: role, TokenFile: tokenFile, HTTP: bao.Client()}}}
	if err := w.Requests(ctx); err != nil {
		t.Fatal(err)
	}
	all, err := s.All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if g := all[0].Registrar; all[0].ID != id || g == nil || g.Certificate != "issued" || g.CertificatePEM == "" {
		t.Fatalf("after the registrar's pass: request %d, %+v", all[0].ID, g)
	}
	if n := len(bao.Requests()); n != 1 {
		t.Fatalf("the PKI was asked %d times, want 1", n)
	}
}

// relayLog is the relay's log as the store reads it.
const relayLog = `CREATE TABLE outbox (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, type text NOT NULL,
		client_id text NOT NULL, payload jsonb NOT NULL, created_at timestamptz NOT NULL, published_at timestamptz);
	CREATE TABLE delivery (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, outbox_id bigint NOT NULL REFERENCES outbox,
		attempt int NOT NULL, state text NOT NULL, next_at timestamptz, status_code int, at timestamptz NOT NULL)`

func TestStoreReplaysDeadDeliveries(t *testing.T) {
	ctx := context.Background()
	clock := at
	s, conn := adminStore(t, &clock)

	// Before the relay is installed its log does not exist: that is said, never an empty log.
	if dead, err := s.Dead(ctx); !errors.Is(err, ErrNoLog) || dead != nil {
		t.Fatalf("no log: %v, %v", dead, err)
	}
	if err := s.Replay(ctx, "1"); !errors.Is(err, ErrNoLog) {
		t.Fatalf("replay without a log = %v", err)
	}

	if _, err := conn.Exec(ctx, relayLog); err != nil {
		t.Fatal(err)
	}
	if dead, err := s.Dead(ctx); err != nil || len(dead) != 0 {
		t.Fatalf("an empty log: %v, %v", dead, err)
	}
	var revoked, settled int64
	if err := conn.QueryRow(ctx, `INSERT INTO outbox (type, client_id, payload, created_at)
		VALUES ('consent.revoked', 'acme.payroll', '{}', $1) RETURNING id`, at).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `INSERT INTO outbox (type, client_id, payload, created_at)
		VALUES ('payment.settled', 'acme.ledger', '{}', $1) RETURNING id`, at).Scan(&settled); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, row := range []struct {
		name, state string
		outbox      int64
		status      *int
		at          time.Time
	}{
		{"old dead", "dead", settled, nil, at.Add(-2 * time.Hour)},
		{"new dead", "dead", revoked, ptr(500), at.Add(-time.Hour)},
		{"delivered", "delivered", revoked, ptr(204), at},
		{"pending", "pending", settled, ptr(503), at},
	} {
		var id string
		if err := conn.QueryRow(ctx, `INSERT INTO delivery (outbox_id, attempt, state, status_code, at)
			VALUES ($1, 8, $2, $3, $4) RETURNING id::text`, row.outbox, row.state, row.status, row.at).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[row.name] = id
	}

	dead, err := s.Dead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(dead) != 2 ||
		dead[0].ID != ids["new dead"] || dead[0].Type != "consent.revoked" || dead[0].ClientID != "acme.payroll" ||
		dead[0].StatusCode == nil || *dead[0].StatusCode != 500 || dead[0].Attempt != 8 || !dead[0].At.Equal(at.Add(-time.Hour)) ||
		dead[1].ID != ids["old dead"] || dead[1].Type != "payment.settled" || dead[1].StatusCode != nil {
		t.Fatalf("dead = %+v, want the two dead deliveries, newest first", dead)
	}

	// Two admins replay the same dead delivery at once: it is made pending once, due now.
	clock = at.Add(3 * time.Hour)
	var wg sync.WaitGroup
	answers := make([]error, 2)
	for i := range answers {
		wg.Add(1)
		go func() { defer wg.Done(); answers[i] = s.Replay(ctx, ids["new dead"]) }()
	}
	wg.Wait()
	var se *StateError
	ok := 0
	for _, err := range answers {
		switch {
		case err == nil:
			ok++
		case !errors.As(err, &se) || se.State != "pending":
			t.Fatalf("the second replay = %v, want the state pending", err)
		}
	}
	var state string
	var next time.Time
	var attempt int
	if err := conn.QueryRow(ctx, `SELECT state, next_at, attempt FROM delivery WHERE id::text = $1`, ids["new dead"]).
		Scan(&state, &next, &attempt); err != nil {
		t.Fatal(err)
	}
	if ok != 1 || state != "pending" || !next.Equal(at.Add(3*time.Hour)) || attempt != 8 {
		t.Fatalf("replayed %d times; the delivery is %s, due %v, attempt %d", ok, state, next, attempt)
	}

	for name, want := range map[string]string{"delivered": "delivered", "pending": "pending"} {
		if err := s.Replay(ctx, ids[name]); !errors.As(err, &se) || se.State != want {
			t.Errorf("replay of the %s delivery = %v", name, err)
		}
	}
	for _, id := range []string{"999999", "abc", ""} {
		if err := s.Replay(ctx, id); !errors.Is(err, ErrUnknown) {
			t.Errorf("replay of %q = %v, want unknown", id, err)
		}
	}
	if dead, err = s.Dead(ctx); err != nil || len(dead) != 1 || dead[0].ID != ids["old dead"] {
		t.Fatalf("after the replay: %+v, %v", dead, err)
	}
}

func ptr(v int) *int { return &v }
