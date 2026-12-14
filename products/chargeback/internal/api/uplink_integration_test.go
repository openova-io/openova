package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/commercial"
	"github.com/openova-io/openova/products/chargeback/internal/commercial/external"
	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/crypto"
	"github.com/openova-io/openova/products/chargeback/internal/federation"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// BSS-302 — the child's side of the instance link through the API: the
// uplink settings, a day reported now, and a statement that leaves the
// outbox and reaches a parent's intake.

const uplSecret = "the-parent-issued-this"

var uplDay = time.Date(2026, 9, 19, 0, 0, 0, 0, time.UTC)

// uplAPI is newAPIAt at instNow with the uplink up wired in (none when nil),
// and the keyring both sides seal and open the link secret with.
func uplAPI(t *testing.T, st *store.Store, up *federation.Uplink) (http.Handler, *client, *crypto.Keyring) {
	t.Helper()
	keys, err := crypto.NewKeyringFromBytes(bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if up != nil {
		up.Store, up.Keys, up.Now = st, keys, func() time.Time { return instNow }
	}
	mail := &recMail{}
	h := New(Deps{
		Store:   st,
		Keys:    keys,
		Mail:    mail,
		Config:  config.Config{PublicURL: "https://billing.t99.omani.works", Profile: "sovereign", OperatorEmails: []string{opEmail}},
		Metrics: metrics.New(),
		Now:     func() time.Time { return instNow },
		Version: "test",
		Modules: allModulesOn,
		Uplink:  up,
	})
	op := &client{t: t, h: h}
	op.signIn(opEmail, mail)
	return h, op, keys
}

// uplUsage is quantity vCPU-hours a customer of this instance ran at at.
func uplUsage(t *testing.T, st *store.Store, slug, quantity string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	c, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: slug, Name: "Uplink " + slug, AdminEmail: "admin@" + slug + ".example", StartDate: "2026-08-01"})
	if err != nil {
		t.Fatal(err)
	}
	src, _, err := st.UpsertSource(ctx, c.ID, "huawei-project", "me-east-215", "p-"+slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertUsage(ctx, []store.UsageRecord{{CustomerID: c.ID, SourceID: src.ID, ResourceID: slug, ResourceKind: "pod", SKU: store.SKUVCPU,
		Quantity: store.Decimal(quantity), Unit: "vcpu-hour", WindowStart: at, WindowEnd: at.Add(time.Hour), Region: "me-east-215"}}); err != nil {
		t.Fatal(err)
	}
}

// uplAudit is the details of the latest audit row of action, "" for none.
func uplAudit(t *testing.T, st *store.Store, action string) string {
	t.Helper()
	var details string
	err := st.DB().QueryRow(`SELECT details::text FROM audit_log WHERE action = $1 ORDER BY id DESC LIMIT 1`, action).Scan(&details)
	if err != nil {
		t.Fatalf("the audit of %s: %v", action, err)
	}
	return details
}

func TestIntegrationUplinkSettings(t *testing.T) {
	st := testdb.Open(t)
	_, op, _ := uplAPI(t, st, nil)
	ctx := context.Background()
	own, err := st.InstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}

	out := op.must("GET", "/api/v1/billing-settings/uplink", http.StatusOK)
	if out["mode"] != "none" || out["url"] != "" || out["secret_set"] != false || out["instance_id"] != own {
		t.Fatalf("a fresh uplink = %v; want mode none, no address, no secret, instance %s", out, own)
	}
	if days, ok := out["days"].([]any); !ok || len(days) != 0 {
		t.Fatalf("a fresh uplink's days = %v; want an empty list", out["days"])
	}

	for name, body := range map[string]map[string]string{
		"push without an address":       {"mode": "push", "secret": uplSecret},
		"push without a secret":         {"mode": "push", "url": "https://billing.parent.example"},
		"an http address":               {"mode": "push", "url": "http://billing.parent.example", "secret": uplSecret},
		"an address with a query":       {"mode": "push", "url": "https://billing.parent.example/?a=1", "secret": uplSecret},
		"an address with a user":        {"mode": "push", "url": "https://me@billing.parent.example", "secret": uplSecret},
		"a mode that is neither":        {"mode": "pull", "url": "https://billing.parent.example", "secret": uplSecret},
		"a secret with a trailing line": {"mode": "push", "url": "https://billing.parent.example", "secret": uplSecret + "\n"},
		"a secret over 256 characters":  {"mode": "push", "url": "https://billing.parent.example", "secret": strings.Repeat("s", 257)},
	} {
		rec, got := op.json("PUT", "/api/v1/billing-settings/uplink", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d %v; want 400", name, rec.Code, got)
		}
	}
	if u, err := st.GetUplink(ctx); err != nil || u.Mode != "none" || len(u.SecretEnc) != 0 {
		t.Fatalf("the uplink after the refusals = %+v %v; want it untouched", u, err)
	}

	rec, out := op.json("PUT", "/api/v1/billing-settings/uplink", map[string]string{"mode": "push", "url": "https://billing.parent.example/", "secret": uplSecret})
	if rec.Code != http.StatusOK || out["mode"] != "push" || out["url"] != "https://billing.parent.example" || out["secret_set"] != true {
		t.Fatalf("push = %d %v; want push to the address without its slash, a secret kept", rec.Code, out)
	}
	if strings.Contains(rec.Body.String(), uplSecret) {
		t.Fatalf("the answer carries the link secret: %s", rec.Body.String())
	}
	details := uplAudit(t, st, "billing.settings.uplink")
	if strings.Contains(details, uplSecret) || !strings.Contains(details, `"secret_changed": true`) || !strings.Contains(details, `"mode": "push"`) {
		t.Fatalf("the audit of push = %s; want the mode and secret_changed true, never the secret", details)
	}
	if u, err := st.GetUplink(ctx); err != nil || bytes.Contains(u.SecretEnc, []byte(uplSecret)) {
		t.Fatalf("the stored secret = %v; want it sealed", err)
	}

	// Off without an address clears it and keeps the secret, so on again
	// needs only the address.
	out = op.mustJSON("PUT", "/api/v1/billing-settings/uplink", map[string]string{"mode": "none"}, http.StatusOK)
	if out["mode"] != "none" || out["url"] != "" || out["secret_set"] != true {
		t.Fatalf("off without an address = %v; want mode none, the secret kept", out)
	}
	if details := uplAudit(t, st, "billing.settings.uplink"); !strings.Contains(details, `"secret_changed": false`) {
		t.Fatalf("the audit of off = %s; want secret_changed false", details)
	}
	out = op.mustJSON("PUT", "/api/v1/billing-settings/uplink", map[string]string{"mode": "push", "url": "https://billing.parent.example"}, http.StatusOK)
	if out["mode"] != "push" || out["secret_set"] != true {
		t.Fatalf("on again with the stored secret = %v; want push", out)
	}
}

func TestIntegrationUplinkRunWithoutTheUplink(t *testing.T) {
	_, plain, _ := uplAPI(t, testdb.Open(t), nil)
	if rec, out := plain.json("POST", "/api/v1/billing-settings/uplink/run", map[string]string{}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("a run on an engine without the uplink = %d %v; want 503", rec.Code, out)
	}
}

func TestIntegrationUplinkRun(t *testing.T) {
	st := testdb.Open(t)
	_, op, _ := uplAPI(t, st, &federation.Uplink{})
	if rec, out := op.json("POST", "/api/v1/billing-settings/uplink/run", map[string]string{}); rec.Code != http.StatusConflict {
		t.Fatalf("a run while the uplink is off = %d %v; want 409", rec.Code, out)
	}
	op.mustJSON("PUT", "/api/v1/billing-settings/uplink", map[string]string{"mode": "push", "url": "https://billing.parent.example", "secret": uplSecret}, http.StatusOK)
	for name, day := range map[string]string{"tomorrow": "2026-09-21", "no date": "20260919", "a day with a time": "2026-09-19T00:00:00Z"} {
		if rec, out := op.json("POST", "/api/v1/billing-settings/uplink/run", map[string]string{"day": day}); rec.Code != http.StatusBadRequest {
			t.Fatalf("a run for %s = %d %v; want 400", name, rec.Code, out)
		}
	}
	if rec, out := op.json("POST", "/api/v1/billing-settings/uplink/run", map[string]string{"day": "2026-09-19", "customer": "acme"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("a run with a field it does not know = %d %v; want 400", rec.Code, out)
	}

	out := op.mustJSON("POST", "/api/v1/billing-settings/uplink/run", map[string]string{}, http.StatusOK)
	if out["day"] != "2026-09-19" || num(out["revision"]) != 1 || out["queued"] != true {
		t.Fatalf("a run for no day = %v; want yesterday, 2026-09-19, queued as revision 1", out)
	}
	out = op.mustJSON("POST", "/api/v1/billing-settings/uplink/run", map[string]string{"day": "2026-09-19"}, http.StatusOK)
	if num(out["revision"]) != 1 || out["queued"] != false {
		t.Fatalf("the same day again = %v; want revision 1, nothing queued", out)
	}
	uplUsage(t, st, "run-a", "2.5", uplDay.Add(10*time.Hour))
	out = op.mustJSON("POST", "/api/v1/billing-settings/uplink/run", map[string]string{"day": "2026-09-19"}, http.StatusOK)
	if num(out["revision"]) != 2 || out["queued"] != true {
		t.Fatalf("the day after usage moved = %v; want revision 2 queued", out)
	}
	out = op.mustJSON("POST", "/api/v1/billing-settings/uplink/run", map[string]string{"day": "2026-09-20"}, http.StatusOK)
	if out["day"] != "2026-09-20" || num(out["revision"]) != 1 || out["queued"] != true {
		t.Fatalf("a run for today = %v; want revision 1 queued", out)
	}

	var n int
	if err := st.DB().QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'billing.uplink.run'`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("run audit rows = %d %v; want 3, one per statement queued", n, err)
	}
	keys := map[string]bool{}
	rows, err := st.DB().Query(`SELECT idempotency_key FROM commercial_outbox WHERE doc_type = $1`, store.OutboxUsageStatement)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys[k] = true
	}
	if len(keys) != 3 || !keys["2026-09-19/1"] || !keys["2026-09-19/2"] || !keys["2026-09-20/1"] {
		t.Fatalf("the outbox holds %v; want 2026-09-19/1, 2026-09-19/2 and 2026-09-20/1", keys)
	}
	got := op.must("GET", "/api/v1/billing-settings/uplink", http.StatusOK)
	days, _ := got["days"].([]any)
	if len(days) != 2 {
		t.Fatalf("the uplink's days = %v; want 2", got["days"])
	}
	if first, _ := days[0].(map[string]any); first["day"] != "2026-09-20" || num(first["revision"]) != 1 || first["closed"] != false {
		t.Fatalf("the latest day = %v; want 2026-09-20 at revision 1", days[0])
	}

	// A day whose total is below zero cannot be stated: 422, nothing queued.
	uplUsage(t, st, "run-neg", "-9", uplDay.Add(-23*time.Hour))
	if rec, out := op.json("POST", "/api/v1/billing-settings/uplink/run", map[string]string{"day": "2026-09-18"}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a run for a day below zero = %d %v; want 422", rec.Code, out)
	}
	if err := st.DB().QueryRow(`SELECT count(*) FROM commercial_outbox WHERE doc_type = $1`, store.OutboxUsageStatement).Scan(&n); err != nil || n != 3 {
		t.Fatalf("outbox statements after the refused day = %d %v; want still 3", n, err)
	}
}

// The child and the parent are one engine here: the instance reports to its
// own intake over TLS, under a source that names its own instance id. The
// usage the parent takes in is under a source of kind bss-instance, which the
// statements leave out, so nothing it takes in is reported again.
func TestIntegrationUplinkReachesTheParentsIntake(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	var told []string
	up := &federation.Uplink{Notify: func(_ context.Context, day, detail string) { told = append(told, day+": "+detail) }}
	h, op, keys := uplAPI(t, st, up)
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	up.Client = srv.Client()

	own, err := st.InstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	acme, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: acmeAdmin, StartDate: "2026-08-01"})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := keys.Seal([]byte(uplSecret))
	if err != nil {
		t.Fatal(err)
	}
	// The API refuses a source for the instance's own id; the store does not.
	src, _, err := st.CreateInstanceSource(ctx, acme.ID, own, store.LinkModePush, "", sealed)
	if err != nil {
		t.Fatal(err)
	}
	op.mustJSON("PUT", "/api/v1/billing-settings/uplink", map[string]string{"mode": "push", "url": srv.URL + "/", "secret": uplSecret}, http.StatusOK)

	queue := func(want int) {
		t.Helper()
		q, err := up.Queue(ctx, uplDay)
		if err != nil || !q.Queued || q.Revision != want {
			t.Fatalf("queue = %+v %v; want revision %d queued", q, err, want)
		}
	}
	entry := func(rev int) store.OutboxEntry {
		t.Helper()
		due, err := st.DueUplinkOutbox(ctx, time.Now().Add(time.Minute), 200)
		if err != nil {
			t.Fatal(err)
		}
		key := uplDay.Format(time.DateOnly) + "/" + strconv.Itoa(rev)
		for _, e := range due {
			if e.IdempotencyKey == key {
				return e
			}
		}
		t.Fatalf("no statement %s in the outbox: %+v", key, due)
		return store.OutboxEntry{}
	}
	deliver := func(rev int) (string, error) {
		e := entry(rev)
		return up.DeliverDocument(ctx, external.Envelope{Type: e.DocType, IdempotencyKey: e.IdempotencyKey, Document: e.Document})
	}
	day := func() store.UplinkDay {
		t.Helper()
		days, err := st.ListUplinkDays(ctx, 40)
		if err != nil || len(days) != 1 {
			t.Fatalf("the uplink's days = %+v %v; want one", days, err)
		}
		return days[0]
	}
	held := func(want string) {
		t.Helper()
		recs, err := st.ListUsageRecords(ctx, src.ID, "instance:"+own)
		if err != nil || len(recs) != 1 || string(recs[0].Quantity) != want {
			t.Fatalf("the parent holds %+v %v; want one line of %s", recs, err, want)
		}
	}

	queue(1) // the day with no usage yet: the instance is heard from
	uplUsage(t, st, "loop-a", "2.5", uplDay.Add(10*time.Hour))
	queue(2)

	if ref, err := deliver(2); err != nil || ref != "2026-09-19/2" {
		t.Fatalf("revision 2 = %q %v; want taken as 2026-09-19/2", ref, err)
	}
	if d := day(); d.Revision != 2 || d.AcceptedAt == nil {
		t.Fatalf("the day after the parent took revision 2 = %+v; want accepted", d)
	}
	held("2.500000")

	// Revision 1 arrives after 2: the parent holds a newer revision, so the
	// answer closes revision 1 as superseded (not a refusal), and the day,
	// already at 2, queues nothing more.
	_, err = deliver(1)
	if !errors.Is(err, external.ErrSuperseded) || errors.Is(err, external.ErrPermanent) || !strings.Contains(err.Error(), "revision 2") {
		t.Fatalf("revision 1 after 2 = %v; want superseded (not refused) naming revision 2", err)
	}
	if d := day(); d.Revision != 2 || d.AcceptedAt == nil {
		t.Fatalf("the day after the superseded answer = %+v; want revision 2 still accepted", d)
	}

	// The parent holds a revision the child never sent (a restored child):
	// the child takes the parent's revision and sends the next one.
	ahead, err := federation.Encode(federation.Statement{Schema: federation.Schema, InstanceID: own, Day: "2026-09-19", Revision: 7,
		Lines: []federation.Line{{SKU: store.SKUVCPU, Unit: "vcpu-hour", Quantity: "9"}}})
	if err != nil {
		t.Fatal(err)
	}
	if rec, out := postStatement(t, h, own, ahead, signed(uplSecret, ahead)); rec.Code != http.StatusOK {
		t.Fatalf("revision 7 straight to the intake = %d %v", rec.Code, out)
	}
	uplUsage(t, st, "loop-b", "1", uplDay.Add(11*time.Hour))
	queue(3)
	// This one leaves through the outbox's own delivery loop, so its row is
	// closed the way the loop closes it.
	loop := &commercial.Deliverer{Store: st, Uplink: up}
	rev3, err := loop.DeliverOne(ctx, entry(3).ID)
	if err != nil || rev3.DeliveredAt == nil || rev3.LastError != "" || !strings.HasPrefix(rev3.ExternalRef, store.OutboxSuperseded) || !strings.Contains(rev3.ExternalRef, "revision 7") {
		t.Fatalf("revision 3 under the parent's 7 = %+v %v; want its row closed as superseded naming revision 7", rev3, err)
	}
	if d := day(); d.Revision != 8 || d.AcceptedAt != nil {
		t.Fatalf("the day after the parent named revision 7 = %+v; want revision 8 queued", d)
	}
	if ref, err := deliver(8); err != nil || ref != "2026-09-19/8" {
		t.Fatalf("revision 8 = %q %v; want taken", ref, err)
	}
	held("3.500000")

	// The parent closes the month: the day is closed once, the operator is
	// told once, and the day queues no more.
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO finance_periods (period, status) VALUES ('2026-09', 'closed')`); err != nil {
		t.Fatal(err)
	}
	uplUsage(t, st, "loop-c", "4", uplDay.Add(12*time.Hour))
	queue(9)
	rev9, err := loop.DeliverOne(ctx, entry(9).ID)
	if err != nil || rev9.DeliveredAt != nil || !strings.Contains(rev9.LastError, "closed") || !rev9.NextAttemptAt.Equal(store.OutboxNeverDue) {
		t.Fatalf("revision 9 into a closed month = %+v %v; want its row refused for good with the parent's reason", rev9, err)
	}
	if d := day(); !d.Closed {
		t.Fatalf("the day after the parent closed its month = %+v; want closed", d)
	}
	if len(told) != 1 || !strings.HasPrefix(told[0], "2026-09-19: ") {
		t.Fatalf("the operator was told %q; want once about 2026-09-19", told)
	}
	if _, err := up.Queue(ctx, uplDay); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("queuing a closed day = %v; want a conflict", err)
	}
	if rec, out := op.json("POST", "/api/v1/billing-settings/uplink/run", map[string]string{"day": "2026-09-19"}); rec.Code != http.StatusConflict {
		t.Fatalf("a run for a closed day = %d %v; want 409", rec.Code, out)
	}
	held("3.500000")

	// The outbox page as the sovereign-admin reads it. Its default view
	// shows the refused statement with the parent's reason and counts it in
	// Failed, the only one there: the superseded one is closed, not failed,
	// and shows only in the full view.
	view := op.must("GET", "/api/v1/commercial/outbox?limit=500", http.StatusOK)
	refusedRow, supersededRow := outboxRow(view, rev9.ID), outboxRow(view, rev3.ID)
	if failed, _ := view["failed"].(float64); failed != 1 || refusedRow == nil || refusedRow["last_error"] != rev9.LastError || supersededRow != nil {
		t.Fatalf("the outbox = %v; want Failed 1 and the refused statement with its reason, the superseded one not there", view)
	}
	all := op.must("GET", "/api/v1/commercial/outbox?limit=500&all=1", http.StatusOK)
	if row := outboxRow(all, rev3.ID); row == nil || row["external_ref"] != rev3.ExternalRef || row["last_error"] != nil {
		t.Fatalf("the full outbox = %v; want the superseded statement closed with its reason and no error", all)
	}
}

// outboxRow is entry id of an outbox document as the API wrote it, nil when
// the document does not list it.
func outboxRow(doc map[string]any, id int64) map[string]any {
	rows, _ := doc["entries"].([]any)
	for _, r := range rows {
		if row, _ := r.(map[string]any); row["id"] == float64(id) {
			return row
		}
	}
	return nil
}

// The codes the intake answers are the ones the uplink acts on, and a refusal
// it writes reads as the uplink's Refusal, every field kept.
func TestIntakeRefusalIsTheUplinksRefusal(t *testing.T) {
	if intakeStaleRevision != federation.RefusalStaleRevision || intakePeriodClosed != federation.RefusalPeriodClosed {
		t.Fatalf("the intake's codes %q %q differ from the uplink's %q %q", intakeStaleRevision, intakePeriodClosed, federation.RefusalStaleRevision, federation.RefusalPeriodClosed)
	}
	in := intakeRefusal{Error: "no", Code: intakePeriodClosed, Current: 4, IssuedThrough: "2026-09-30", ClosedMonth: "2026-09"}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var got federation.Refusal
	if err := dec.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got != (federation.Refusal{Error: "no", Code: intakePeriodClosed, Current: 4, IssuedThrough: "2026-09-30", ClosedMonth: "2026-09"}) {
		t.Fatalf("the intake's refusal reads as %+v", got)
	}
}

// The uplink routes ask for their permission before any query (nil store).
func TestUplinkRoutesRefusePerRole(t *testing.T) {
	h := newAuthzHandler()
	a := "11111111-1111-1111-1111-111111111111"
	billingOp := &store.Session{Email: "op@nc.example", Role: store.RoleBillingOperator, Roles: []store.RoleBinding{{Role: store.RoleBillingOperator, ScopeKind: store.ScopeKindSovereign}}}
	owner := &store.Session{Email: "owner@a.example", Role: store.RoleCustomerOwner, CustomerID: &a, Roles: []store.RoleBinding{{Role: store.RoleCustomerOwner, ScopeKind: store.ScopeKindCustomer, CustomerID: &a}}}
	for _, c := range []struct {
		name   string
		sess   *store.Session
		method string
		path   string
		perm   string
	}{
		{"billing-operator sets the uplink", billingOp, "PUT", "/api/v1/billing-settings/uplink", "settings.manage"},
		{"billing-operator reports a day now", billingOp, "POST", "/api/v1/billing-settings/uplink/run", "settings.manage"},
		{"customer-owner reads the uplink", owner, "GET", "/api/v1/billing-settings/uplink", "metering.read"},
		{"customer-owner sets the uplink", owner, "PUT", "/api/v1/billing-settings/uplink", "settings.manage"},
	} {
		rec := do(t, h, c.sess, c.method, c.path, `{}`)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), c.perm) {
			t.Errorf("%s = %d %s; want 403 naming %s", c.name, rec.Code, rec.Body.String(), c.perm)
		}
	}
}
