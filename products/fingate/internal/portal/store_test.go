package portal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/openova-io/openova/products/fingate/internal/registrar"
)

// DatabaseEnv names the PostgreSQL the store tests run against; without it they are skipped.
const DatabaseEnv = "FINGATE_TEST_DATABASE_URL"

// schemaURL creates an empty schema for one test and returns the address that uses it.
func schemaURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv(DatabaseEnv)
	if base == "" {
		t.Skipf("%s is not set", DatabaseEnv)
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "fingate_test_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(context.Background())
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func TestStoreKeepsOneRowPerRegistration(t *testing.T) {
	ctx := context.Background()
	address := schemaURL(t)
	reg, err := registrar.Open(ctx, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)
	clock := at
	s, err := Open(ctx, address, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}

	first := good(t)
	if broken := first.Check(at); len(broken) != 0 {
		t.Fatal(broken)
	}
	created, err := s.Create(ctx, "user-1", first)
	if err != nil {
		t.Fatal(err)
	}
	if created.ID == 0 || created.State != "submitted" || !created.CreatedAt.Equal(at) || created.PartnerID != "acme" {
		t.Fatalf("created = %+v", created)
	}
	second := good(t)
	second.Application.ID = "ledger"
	second.Check(at)
	clock = at.Add(time.Hour)
	if _, err := s.Create(ctx, "user-1", second); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, "user-2", second); err != nil {
		t.Fatal(err)
	}

	mine, err := s.Mine(ctx, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(mine) != 2 || mine[1].ID != created.ID || mine[0].ID <= created.ID {
		t.Fatalf("mine = %+v, want two rows, newest first", mine)
	}
	var stored Submission
	if err := json.Unmarshal(mine[1].Application, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Contacts[0] != "dev@acme.example" || stored.Application.ID != "payroll" ||
		stored.Application.RedirectURIs[0] != "https://acme.example/callback" || stored.Application.CertificateRequest != first.Application.CertificateRequest {
		t.Fatalf("stored form = %+v", stored)
	}
	if mine[1].Registrar != nil || mine[1].DecidedAt != nil || !mine[0].CreatedAt.Equal(at.Add(time.Hour)) {
		t.Fatalf("a submitted request carries %+v, decided %v, created %v", mine[1].Registrar, mine[1].DecidedAt, mine[0].CreatedAt)
	}
	if other, err := s.Mine(ctx, "user-3"); err != nil || len(other) != 0 {
		t.Fatalf("another user sees %d request(s), %v", len(other), err)
	}

	// The bank approves the first request; the registrar registers its client and signs its certificate.
	conn, err := pgx.Connect(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	// The client id is the registrar's own: <partner>.<application>.<namespace>.
	payroll := registrar.ClientID("org-acme", "acme", "payroll")
	if _, err := conn.Exec(ctx, `INSERT INTO registrar_clients (client_id, partner_id, application_id, redirect_uris, desired, state, message, updated_at)
		VALUES ($1, 'acme', 'payroll', '{https://acme.example/callback}', 'active', 'ready', 'registered', now())`, payroll); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE onboarding_request SET state = 'approved', decided_by = 'bank-1', decided_at = now() WHERE id = ` + strconv.FormatInt(created.ID, 10),
		`INSERT INTO registrar_certificate_requests (partner_id, application_id, request, state, message)
			VALUES ('acme', 'payroll', 'old', 'refused', 'the key is too short')`,
		`INSERT INTO registrar_certificate_requests (partner_id, application_id, request, state, certificate)
			VALUES ('acme', 'payroll', 'new', 'issued', 'PEM')`,
		`INSERT INTO registrar_certificate_requests (partner_id, application_id, request, state, message)
			VALUES ('acme', 'ledger', 'other', 'refused', 'not this application')`,
	} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	mine, err = s.Mine(ctx, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	want := Registration{ClientID: "acme.payroll.org-acme", Client: "ready", ClientMessage: "registered", Certificate: "issued", CertificatePEM: "PEM"}
	if mine[1].State != "approved" || mine[1].DecidedAt == nil || mine[1].Registrar == nil || *mine[1].Registrar != want {
		t.Fatalf("approved request = %+v, registrar %+v, want %+v", mine[1], mine[1].Registrar, want)
	}
	if mine[0].Registrar != nil {
		t.Fatalf("the submitted request carries %+v", mine[0].Registrar)
	}

	// The bank suspends the client: it may not sign in, whatever state the registrar reached.
	if _, err := conn.Exec(ctx, `UPDATE registrar_clients SET desired = 'suspended' WHERE client_id = $1`, payroll); err != nil {
		t.Fatal(err)
	}
	if mine, err = s.Mine(ctx, "user-1"); err != nil {
		t.Fatal(err)
	}
	want.Client = "suspended"
	if mine[1].Registrar == nil || *mine[1].Registrar != want {
		t.Fatalf("suspended client = %+v, want %+v", mine[1].Registrar, want)
	}

	// Approved before the registrar has registered a client: the request says so with an empty
	// client and shows the certificate request the registrar refused.
	if _, err := conn.Exec(ctx, `UPDATE onboarding_request SET state = 'approved', decided_at = now() WHERE id = `+strconv.FormatInt(mine[0].ID, 10)); err != nil {
		t.Fatal(err)
	}
	mine, err = s.Mine(ctx, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	want = Registration{Certificate: "refused", CertificateMessage: "not this application"}
	if mine[0].Registrar == nil || *mine[0].Registrar != want {
		t.Fatalf("approved request = %+v, want %+v", mine[0].Registrar, want)
	}

	// Opening again applies nothing twice.
	again, err := Open(ctx, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM portal_migrations`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("portal_migrations holds %d row(s), %v", n, err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM onboarding_request`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("onboarding_request holds %d row(s), %v", n, err)
	}
	// The state cannot say decided without a time.
	if _, err := conn.Exec(ctx, `UPDATE onboarding_request SET state = 'declined', decided_at = NULL`); err == nil {
		t.Fatal("a decided request without a decision time was accepted")
	}
}

func TestStoreReportsAnUnreachableDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Open(ctx, "postgres://nobody@127.0.0.1:1/none?connect_timeout=1", nil); err == nil {
		t.Fatal("Open succeeded without a database")
	}
	if _, err := Open(ctx, "::not an address", nil); err == nil {
		t.Fatal("Open accepted an address it cannot read")
	}
}
