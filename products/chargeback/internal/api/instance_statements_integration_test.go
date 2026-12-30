package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/federation"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// A child instance's source (kind bss-instance) and the signed route it sends
// its daily usage statement to, through the API with a pinned clock.

const (
	instChild  = "0b6f3c7e-2d1a-4f6e-9c3b-5a7d8e9f0a1b"
	instChild2 = "7c1d2e3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f"
	instDay    = "2026-09-14"
)

var instNow = time.Date(2026, 9, 20, 10, 0, 0, 0, time.UTC)

// instSetup is the API at instNow with the operator signed in and one
// customer, acme.
func instSetup(t *testing.T) (http.Handler, *store.Store, *client, store.Customer) {
	t.Helper()
	h, st, mail := setupAPIAt(t, instNow)
	op := &client{t: t, h: h}
	op.signIn(opEmail, mail)
	acme, err := st.CreateCustomer(context.Background(), store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: acmeAdmin, StartDate: "2026-08-01"})
	if err != nil {
		t.Fatal(err)
	}
	return h, st, op, acme
}

// instSource creates the source of a child instance through the API and
// returns its id and the link secret answered with it.
func instSource(t *testing.T, op *client, customerID, instanceID string) (string, string) {
	t.Helper()
	out := op.mustJSON("POST", "/api/v1/customers/"+customerID+"/sources", map[string]string{"kind": "bss-instance", "project_id": instanceID}, http.StatusCreated)
	id, _ := out["id"].(string)
	secret, _ := out["link_secret"].(string)
	if id == "" || secret == "" {
		t.Fatalf("a new push source answered %v; want an id and a link_secret", out)
	}
	return id, secret
}

// instBody is a statement of the child for instDay.
func instBody(t *testing.T, instanceID string, revision int, lines ...federation.Line) []byte {
	t.Helper()
	if lines == nil {
		lines = []federation.Line{}
	}
	b, err := json.Marshal(federation.Statement{Schema: federation.Schema, InstanceID: instanceID, Day: instDay, Revision: revision, Lines: lines})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func instLine(sku, qty string) federation.Line {
	return federation.Line{SKU: sku, Unit: "hour", Quantity: qty}
}

// postStatement sends body to the intake of instanceID with the signature
// header sig (none when empty); no session cookie, as a child has none.
func postStatement(t *testing.T, h http.Handler, instanceID string, body []byte, sig string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/instances/"+instanceID+"/usage-statements", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if sig != "" {
		req.Header.Set(federation.SignatureHeader, sig)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func signed(secret string, body []byte) string {
	return federation.Sign([]byte(secret), body)
}

// wantIntake fails unless the answer has the status and, for a refusal, the
// code.
func wantIntake(t *testing.T, what string, rec *httptest.ResponseRecorder, out map[string]any, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("%s = %d %s; want %d", what, rec.Code, rec.Body.String(), status)
	}
	if code != "" && out["code"] != code {
		t.Fatalf("%s answered code %v (%s); want %s", what, out["code"], rec.Body.String(), code)
	}
}

func TestIntegrationInstanceSourceCreate(t *testing.T) {
	_, st, op, acme := instSetup(t)
	path := "/api/v1/customers/" + acme.ID + "/sources"

	out := op.mustJSON("POST", path, map[string]string{"kind": "bss-instance", "project_id": instChild}, http.StatusCreated)
	secret, _ := out["link_secret"].(string)
	if out["kind"] != "bss-instance" || out["link_mode"] != "push" || out["project_id"] != instChild ||
		len(secret) != 26 || strings.Trim(secret, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
		t.Fatalf("new push source = %v; want kind bss-instance, link_mode push, the child's id and a link secret of 26 base32 characters", out)
	}
	again := op.mustJSON("POST", path, map[string]string{"kind": "bss-instance", "project_id": instChild}, http.StatusOK)
	if again["id"] != out["id"] || again["link_secret"] != nil {
		t.Fatalf("the same child again = %v; want the same source and no secret", again)
	}
	none := op.mustJSON("POST", path, map[string]string{"kind": "bss-instance", "project_id": instChild2, "link_mode": "none"}, http.StatusCreated)
	if none["link_mode"] != "none" || none["link_secret"] != nil {
		t.Fatalf("new source of link mode none = %v; want no secret", none)
	}
	if rec, _ := op.json("POST", path, map[string]string{"kind": "bss-instance", "project_id": instChild, "link_mode": "none"}); rec.Code != http.StatusConflict {
		t.Fatalf("the push child again as none = %d %s; want 409", rec.Code, rec.Body.String())
	}

	rec, _ := op.do("GET", path, "", nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), secret) || !strings.Contains(rec.Body.String(), `"link_mode":"push"`) {
		t.Fatalf("list of sources = %d %s; want the link mode and never the secret", rec.Code, rec.Body.String())
	}
	var n int
	if err := st.DB().QueryRow(`SELECT count(*) FROM credentials WHERE kind = 'hmac' AND access_key = $1 AND customer_id = $2`, instChild, acme.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("hmac credentials of the push child = %d %v; want 1", n, err)
	}
	if err := st.DB().QueryRow(`SELECT count(*) FROM credentials WHERE encode(secret_key_enc, 'escape') LIKE '%' || $1 || '%'`, secret).Scan(&n); err != nil || n != 0 {
		t.Fatalf("credentials holding the secret in the clear = %d %v; want 0", n, err)
	}
	if err := st.DB().QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'source.create' AND details->>'link_mode' IN ('push', 'none')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("source.create audit entries with a link mode = %d %v; want 2", n, err)
	}
}

func TestIntegrationInstanceSourceCreateRejects(t *testing.T) {
	_, st, op, acme := instSetup(t)
	ctx := context.Background()
	path := "/api/v1/customers/" + acme.ID + "/sources"
	own, err := st.InstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cloud, err := st.CreatePriceBook(ctx, store.PriceBookInput{Name: "cloud", Currency: "OMR", AnnualDivisor: 8760, BillStopped: "none"})
	if err != nil {
		t.Fatal(err)
	}
	platform, err := st.CreatePriceBook(ctx, store.PriceBookInput{Name: "platform", Currency: "OMR", AnnualDivisor: 8760, BillStopped: "none", Scope: store.LayerPlatform})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		body map[string]string
	}{
		{"upper case id", map[string]string{"kind": "bss-instance", "project_id": strings.ToUpper(instChild)}},
		{"no id", map[string]string{"kind": "bss-instance"}},
		{"a region", map[string]string{"kind": "bss-instance", "project_id": instChild, "region": "me-east-215"}},
		{"a scope token", map[string]string{"kind": "bss-instance", "project_id": instChild, "scope_token": "tok"}},
		{"link mode pull", map[string]string{"kind": "bss-instance", "project_id": instChild, "link_mode": "pull"}},
		{"its own id", map[string]string{"kind": "bss-instance", "project_id": own}},
		{"a link mode on a cloud project", map[string]string{"kind": "huawei-project", "region": "me-east-215", "project_id": "ok-a", "link_mode": "push"}},
		{"a cloud price book", map[string]string{"kind": "bss-instance", "project_id": instChild, "price_book_id": cloud.ID}},
		{"a price book that does not exist", map[string]string{"kind": "bss-instance", "project_id": instChild, "price_book_id": "00000000-0000-0000-0000-000000000000"}},
	} {
		if rec, _ := op.json("POST", path, tc.body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s; want 400", tc.name, rec.Code, rec.Body.String())
		}
	}
	// A refused book creates nothing: the next create is new and answers
	// the secret.
	instSource(t, op, acme.ID, instChild)
	booked := op.mustJSON("POST", path, map[string]string{"kind": "bss-instance", "project_id": instChild2, "price_book_id": platform.ID}, http.StatusCreated)
	if booked["price_book_id"] != platform.ID || booked["link_secret"] == nil {
		t.Fatalf("new source with a platform book = %v; want the book and a link secret", booked)
	}
	bravo, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "bravo", Name: "Bravo", AdminEmail: bravoAdmin, StartDate: "2026-08-01"})
	if err != nil {
		t.Fatal(err)
	}
	if rec, _ := op.json("POST", "/api/v1/customers/"+bravo.ID+"/sources", map[string]string{"kind": "bss-instance", "project_id": instChild}); rec.Code != http.StatusConflict {
		t.Fatalf("acme's child as bravo's source = %d %s; want 409", rec.Code, rec.Body.String())
	}
	var n int
	if err := st.DB().QueryRow(`SELECT count(*) FROM credentials`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("credentials after the refusals = %d %v; want only acme's two", n, err)
	}
}

func TestIntegrationInstanceSourceGuards(t *testing.T) {
	h, _, op, acme := instSetup(t)
	id, secret := instSource(t, op, acme.ID, instChild)
	if rec, _ := op.json("POST", "/api/v1/sources/"+id+"/credential", map[string]string{"access_key": "AK", "secret_key": "SK"}); rec.Code != http.StatusConflict {
		t.Fatalf("a cloud credential on a child's source = %d %s; want 409", rec.Code, rec.Body.String())
	}
	if rec, _ := op.do("POST", "/api/v1/sources/"+id+"/verify", "", nil); rec.Code != http.StatusConflict {
		t.Fatalf("verify a child's source = %d %s; want 409", rec.Code, rec.Body.String())
	}
	for _, field := range []string{"region", "project_id", "scope_token", "domain_id"} {
		if rec, _ := op.json("PATCH", "/api/v1/sources/"+id, map[string]string{field: instChild2}); rec.Code != http.StatusBadRequest {
			t.Fatalf("patch %s of a child's source = %d %s; want 400", field, rec.Code, rec.Body.String())
		}
	}
	body := instBody(t, instChild, 1, instLine("vcpu-hours", "1"))
	op.mustJSON("PATCH", "/api/v1/sources/"+id, map[string]bool{"disabled": true}, http.StatusOK)
	rec, out := postStatement(t, h, instChild, body, signed(secret, body))
	wantIntake(t, "a statement to a disabled source", rec, out, http.StatusNotFound, intakeUnknownInstance)
	op.mustJSON("PATCH", "/api/v1/sources/"+id, map[string]bool{"disabled": false}, http.StatusOK)
	rec, out = postStatement(t, h, instChild, body, signed(secret, body))
	wantIntake(t, "a statement once enabled again", rec, out, http.StatusOK, "")
}

func TestIntegrationInstanceStatementIntake(t *testing.T) {
	h, st, op, acme := instSetup(t)
	ctx := context.Background()
	id, secret := instSource(t, op, acme.ID, instChild)

	rev1 := instBody(t, instChild, 1, instLine("vcpu-hours", "12.5"), instLine("ram-gb-hours", "48"))
	rec, out := postStatement(t, h, instChild, rev1, signed(secret, rev1))
	wantIntake(t, "revision 1", rec, out, http.StatusOK, "")
	if out["accepted"] != true || num(out["lines"]) != 2 || num(out["replacedRevision"]) != 0 || out["duplicate"] != nil {
		t.Fatalf("revision 1 answered %v; want accepted, 2 lines, nothing replaced", out)
	}
	if n, err := st.UsageCount(ctx, id); err != nil || n != 2 {
		t.Fatalf("usage records after revision 1 = %d %v; want 2", n, err)
	}
	src := op.must("GET", "/api/v1/sources/"+id, http.StatusOK)
	if src["status"] != "verified" {
		t.Fatalf("the source after a statement = %v; want verified", src["status"])
	}

	rec, out = postStatement(t, h, instChild, rev1, signed(secret, rev1))
	wantIntake(t, "revision 1 again", rec, out, http.StatusOK, "")
	if out["duplicate"] != true || num(out["lines"]) != 0 {
		t.Fatalf("revision 1 again answered %v; want a duplicate that writes nothing", out)
	}

	rev2 := instBody(t, instChild, 2, instLine("vcpu-hours", "13"))
	rec, out = postStatement(t, h, instChild, rev2, signed(secret, rev2))
	wantIntake(t, "revision 2", rec, out, http.StatusOK, "")
	if num(out["lines"]) != 1 || num(out["replacedRevision"]) != 1 {
		t.Fatalf("revision 2 answered %v; want 1 line replacing revision 1", out)
	}
	if n, err := st.UsageCount(ctx, id); err != nil || n != 1 {
		t.Fatalf("usage records after revision 2 = %d %v; want the day replaced by 1", n, err)
	}

	late := instBody(t, instChild, 1, instLine("vcpu-hours", "99"))
	rec, out = postStatement(t, h, instChild, late, signed(secret, late))
	wantIntake(t, "revision 1 after revision 2", rec, out, http.StatusConflict, intakeStaleRevision)
	if num(out["current"]) != 2 {
		t.Fatalf("the stale revision answered %v; want current 2", out)
	}
	same := instBody(t, instChild, 2, instLine("vcpu-hours", "14"))
	rec, out = postStatement(t, h, instChild, same, signed(secret, same))
	wantIntake(t, "revision 2 with another body", rec, out, http.StatusConflict, intakeStaleRevision)
	if n, err := st.UsageCount(ctx, id); err != nil || n != 1 {
		t.Fatalf("usage records after the refusals = %d %v; want 1", n, err)
	}
}

func TestIntegrationInstanceStatementRejects(t *testing.T) {
	h, st, op, acme := instSetup(t)
	ctx := context.Background()
	id, secret := instSource(t, op, acme.ID, instChild)
	op.mustJSON("POST", "/api/v1/customers/"+acme.ID+"/sources", map[string]string{"kind": "bss-instance", "project_id": instChild2, "link_mode": "none"}, http.StatusCreated)
	body := instBody(t, instChild, 1, instLine("vcpu-hours", "1"))

	rec, out := postStatement(t, h, "5d6e7f80-91a2-4b3c-8d4e-5f6a7b8c9d0e", instBody(t, "5d6e7f80-91a2-4b3c-8d4e-5f6a7b8c9d0e", 1), signed(secret, body))
	wantIntake(t, "an instance no source names", rec, out, http.StatusNotFound, intakeUnknownInstance)
	rec, out = postStatement(t, h, "not-a-uuid", body, signed(secret, body))
	wantIntake(t, "an id that is no instance id", rec, out, http.StatusNotFound, intakeUnknownInstance)

	other := instBody(t, instChild2, 1, instLine("vcpu-hours", "1"))
	rec, out = postStatement(t, h, instChild2, other, signed(secret, other))
	wantIntake(t, "a child of link mode none", rec, out, http.StatusUnauthorized, intakeBadSignature)

	rec, out = postStatement(t, h, instChild, body, "")
	wantIntake(t, "no signature", rec, out, http.StatusUnauthorized, intakeBadSignature)
	rec, out = postStatement(t, h, instChild, body, signed(secret+"x", body))
	wantIntake(t, "another secret's signature", rec, out, http.StatusUnauthorized, intakeBadSignature)
	rec, out = postStatement(t, h, instChild, append([]byte(" "), body...), signed(secret, body))
	wantIntake(t, "a signature over other bytes", rec, out, http.StatusUnauthorized, intakeBadSignature)

	big := bytes.Repeat([]byte("x"), 1<<20+1)
	rec, out = postStatement(t, h, instChild, big, signed(secret, big))
	wantIntake(t, "a body one byte over 1 MiB", rec, out, http.StatusRequestEntityTooLarge, intakeTooLarge)
	// The size is checked before the instance, and the signature before the
	// statement is read.
	rec, out = postStatement(t, h, "5d6e7f80-91a2-4b3c-8d4e-5f6a7b8c9d0e", big, signed(secret, big))
	wantIntake(t, "a body over 1 MiB to an instance no source names", rec, out, http.StatusRequestEntityTooLarge, intakeTooLarge)
	rec, out = postStatement(t, h, instChild, []byte("{"), signed(secret+"x", []byte("{")))
	wantIntake(t, "no statement under another secret's signature", rec, out, http.StatusUnauthorized, intakeBadSignature)
	atCap := bytes.Repeat([]byte("x"), 1<<20)
	rec, out = postStatement(t, h, instChild, atCap, signed(secret, atCap))
	wantIntake(t, "a body of 1 MiB that is no statement", rec, out, http.StatusUnprocessableEntity, intakeInvalidStatement)

	for name, bad := range map[string][]byte{
		"another instance's id": instBody(t, instChild2, 1, instLine("vcpu-hours", "1")),
		"revision 0":            instBody(t, instChild, 0, instLine("vcpu-hours", "1")),
		"a negative quantity":   instBody(t, instChild, 1, instLine("vcpu-hours", "-1")),
		"a field it does not know": []byte(`{"schema":"` + federation.Schema + `","instanceId":"` + instChild + `","day":"` + instDay +
			`","revision":1,"lines":[],"customer":"acme"}`),
		"tomorrow": []byte(`{"schema":"` + federation.Schema + `","instanceId":"` + instChild + `","day":"2026-09-21","revision":1,"lines":[]}`),
	} {
		rec, out = postStatement(t, h, instChild, bad, signed(secret, bad))
		wantIntake(t, name, rec, out, http.StatusUnprocessableEntity, intakeInvalidStatement)
	}
	// A source that keeps its credential but no longer pushes takes nothing,
	// even signed with that credential.
	if _, err := st.DB().Exec(`UPDATE cost_sources SET link_mode = 'none' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	rec, out = postStatement(t, h, instChild, body, signed(secret, body))
	wantIntake(t, "a source with a credential that no longer pushes", rec, out, http.StatusUnauthorized, intakeBadSignature)
	if n, err := st.UsageCount(ctx, id); err != nil || n != 0 {
		t.Fatalf("usage records after the refusals = %d %v; want 0", n, err)
	}
	src := op.must("GET", "/api/v1/sources/"+id, http.StatusOK)
	if src["status"] != "pending" {
		t.Fatalf("the source after refusals only = %v; want pending", src["status"])
	}
}

func TestIntegrationInstanceStatementPeriodClosed(t *testing.T) {
	h, st, op, acme := instSetup(t)
	ctx := context.Background()
	db := st.DB()
	id, secret := instSource(t, op, acme.ID, instChild)
	send := func(rev int, qty string) (*httptest.ResponseRecorder, map[string]any) {
		b := instBody(t, instChild, rev, instLine("vcpu-hours", qty))
		return postStatement(t, h, instChild, b, signed(secret, b))
	}
	if rec, out := send(1, "1"); rec.Code != http.StatusOK {
		t.Fatalf("revision 1 = %d %v", rec.Code, out)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO finance_periods (period, status) VALUES ('2026-09', 'closed')`); err != nil {
		t.Fatal(err)
	}
	rec, out := send(2, "2")
	wantIntake(t, "a day of a closed month", rec, out, http.StatusConflict, intakePeriodClosed)
	if out["closedMonth"] != "2026-09" {
		t.Fatalf("the closed month answered %v; want closedMonth 2026-09", out)
	}
	if _, err := db.ExecContext(ctx, `UPDATE finance_periods SET status = 'reopened' WHERE period = '2026-09'`); err != nil {
		t.Fatal(err)
	}
	rec, out = send(2, "2")
	wantIntake(t, "a day of a reopened month", rec, out, http.StatusOK, "")

	if _, err := db.ExecContext(ctx, `INSERT INTO statements (customer_id, period_start, period_end, currency, subtotal, tax_rate, tax, total, status, issued_at)
		VALUES ($1, '2026-09-01', '2026-09-30', 'OMR', 1, 0, 0, 1, 'issued', now())`, acme.ID); err != nil {
		t.Fatal(err)
	}
	rec, out = send(3, "3")
	wantIntake(t, "a day an issued statement covers", rec, out, http.StatusConflict, intakePeriodClosed)
	if out["issuedThrough"] != "2026-09-30" {
		t.Fatalf("the billed day answered %v; want issuedThrough 2026-09-30", out)
	}
	recs, err := st.ListUsageRecords(ctx, id, "instance:"+instChild)
	if err != nil || len(recs) != 1 || recs[0].Quantity != "2.000000" {
		t.Fatalf("usage after the refusal = %+v %v; want revision 2's one line", recs, err)
	}
}

func TestIntegrationInstanceStatementBusy(t *testing.T) {
	h, st, op, acme := instSetup(t)
	ctx := context.Background()
	id, secret := instSource(t, op, acme.ID, instChild)
	tx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, store.UsageImportLockKey, id); err != nil {
		t.Fatal(err)
	}
	body := instBody(t, instChild, 1, instLine("vcpu-hours", "1"))
	rec, out := postStatement(t, h, instChild, body, signed(secret, body))
	wantIntake(t, "a statement while the source is held", rec, out, http.StatusServiceUnavailable, intakeBusy)
	if got := rec.Header().Get("Retry-After"); got != strconv.Itoa(intakeBusyRetrySeconds) {
		t.Fatalf("Retry-After = %q; want %d", got, intakeBusyRetrySeconds)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	rec, out = postStatement(t, h, instChild, body, signed(secret, body))
	wantIntake(t, "the statement sent again", rec, out, http.StatusOK, "")
}

func TestIntegrationInstanceStatementUnopenableSecret(t *testing.T) {
	h, st, op, acme := instSetup(t)
	_, secret := instSource(t, op, acme.ID, instChild)
	if _, err := st.DB().Exec(`UPDATE credentials SET secret_key_enc = '\x0001'::bytea WHERE access_key = $1`, instChild); err != nil {
		t.Fatal(err)
	}
	body := instBody(t, instChild, 1, instLine("vcpu-hours", "1"))
	rec, out := postStatement(t, h, instChild, body, signed(secret, body))
	if rec.Code != http.StatusInternalServerError || out["code"] != nil {
		t.Fatalf("a link secret that cannot be opened = %d %s; want 500, never a refusal of the statement", rec.Code, rec.Body.String())
	}
}
