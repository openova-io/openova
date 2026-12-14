package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// upDay is the day the uplink tests report.
var upDay = time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC)

// upUsage is one usage record of src, an hour starting at.
func upUsage(src store.CostSource, resource, sku, unit, quantity string, at time.Time) store.UsageRecord {
	return store.UsageRecord{CustomerID: src.CustomerID, SourceID: src.ID, ResourceID: resource, ResourceKind: "pod", SKU: sku, Quantity: store.Decimal(quantity), Unit: unit,
		WindowStart: at, WindowEnd: at.Add(time.Hour), Region: "me-east-215"}
}

func upWrite(t *testing.T, st *store.Store, recs ...store.UsageRecord) {
	t.Helper()
	if _, err := st.UpsertUsage(context.Background(), recs); err != nil {
		t.Fatalf("write usage: %v", err)
	}
}

// upDoc is a build that counts its calls and writes a document naming the
// revision it was asked for.
func upDoc(calls *int) func(int) ([]byte, error) {
	return func(rev int) ([]byte, error) {
		*calls++
		return []byte(fmt.Sprintf(`{"day":"x","revision":%d}`, rev)), nil
	}
}

func upHeld(t *testing.T, st *store.Store) map[string]store.UplinkDay {
	t.Helper()
	days, err := st.ListUplinkDays(context.Background(), 400)
	if err != nil {
		t.Fatalf("list the days: %v", err)
	}
	out := map[string]store.UplinkDay{}
	for _, d := range days {
		out[d.Day] = d
	}
	return out
}

func upOutboxKeys(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(context.Background(), `SELECT idempotency_key FROM commercial_outbox WHERE doc_type = $1 ORDER BY id`, store.OutboxUsageStatement)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	keys := []string{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	return keys
}

// The uplink starts off; push needs an https parent address and a secret;
// a secret given once is kept when the next write gives none.
func TestIntegrationUplinkSettingsKeepTheSecret(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	u, err := st.GetUplink(ctx)
	if err != nil || u.Mode != store.LinkModeNone || u.URL != "" || u.SecretEnc != nil {
		t.Fatalf("a new instance's uplink = %+v %v; want mode none, no address, no secret", u, err)
	}
	for _, bad := range []struct{ mode, url string }{
		{"bogus", "https://parent.example"},
		{store.LinkModePush, "https://parent.example"},
		{store.LinkModePush, ""},
		{store.LinkModeNone, "http://parent.example"},
		{store.LinkModeNone, "https://user@parent.example"},
		{store.LinkModeNone, "https://parent.example/a?b=c"},
		{store.LinkModeNone, "https://parent.example/a#b"},
		{store.LinkModeNone, "https:parent.example"},
		{store.LinkModeNone, "https:///no-host"},
	} {
		if _, err := st.SetUplink(ctx, bad.mode, bad.url, nil); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("set uplink %q %q without a secret = %v; want ErrInvalid", bad.mode, bad.url, err)
		}
	}
	u, err = st.SetUplink(ctx, store.LinkModePush, "  https://parent.example/bss/ ", []byte("sealed-1"))
	if err != nil || u.Mode != store.LinkModePush || u.URL != "https://parent.example/bss" || string(u.SecretEnc) != "sealed-1" {
		t.Fatalf("set push = %+v %v; want push to https://parent.example/bss with the secret", u, err)
	}
	if u, err = st.SetUplink(ctx, store.LinkModeNone, "https://parent.example/bss", nil); err != nil || string(u.SecretEnc) != "sealed-1" {
		t.Fatalf("set none = %+v %v; want the secret kept", u, err)
	}
	if u, err = st.SetUplink(ctx, store.LinkModePush, "https://parent.example/bss", nil); err != nil || u.Mode != store.LinkModePush || string(u.SecretEnc) != "sealed-1" {
		t.Fatalf("push again with the stored secret = %+v %v", u, err)
	}
	if u, err = st.SetUplink(ctx, store.LinkModePush, "https://other.example", []byte("sealed-2")); err != nil || string(u.SecretEnc) != "sealed-2" {
		t.Fatalf("a new secret = %+v %v; want it stored", u, err)
	}
	if _, err := st.SetUplink(ctx, store.LinkModePush, "", nil); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("push without an address = %v; want ErrInvalid", err)
	}
	if got, err := st.GetUplink(ctx); err != nil || got.URL != "https://other.example" || string(got.SecretEnc) != "sealed-2" {
		t.Fatalf("a refused write changed the uplink: %+v %v", got, err)
	}
}

// A day's lines are the platform SKUs every customer ran, summed per SKU;
// another SKU, another day and what a child instance reported stay out.
func TestIntegrationUplinkLinesAreThePlatformUsage(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	a := mkSource(t, st, mkCustomer(t, st, "up-a").ID, "pa")
	bc := mkCustomer(t, st, "up-b")
	b := mkSource(t, st, bc.ID, "pb")
	child := mkInstanceSource(t, st, bc.ID, "7d1c2b3a-4e5f-4a6b-8c7d-9e0f1a2b3c4d")
	next := upDay.Add(24 * time.Hour)
	childRec := upUsage(child, "instance:"+child.ProjectID, store.SKUVCPU, "vcpu-hour", "100", upDay)
	childRec.ResourceKind = store.SourceKindBSSInstance
	childRec.WindowEnd = upDay.Add(24 * time.Hour)
	upWrite(t, st,
		upUsage(a, "pod-1", store.SKUVCPU, "vcpu-hour", "1.5", upDay.Add(time.Hour)),
		upUsage(b, "pod-2", store.SKUVCPU, "vcpu-hour", "2.25", upDay.Add(23*time.Hour)),
		upUsage(a, "pod-1", store.SKUMem, "gib-hour", "4", upDay.Add(time.Hour)),
		upUsage(b, "pvc-1", store.SKUPVC, "gib-hour", "10", upDay),
		upUsage(a, "vm-1", "ecs.s6.large.2", "instance-hour", "1", upDay),
		upUsage(a, "pod-1", store.SKUVCPU, "vcpu-hour", "0.5", next),
		upUsage(a, "pod-1", store.SKUVCPU, "vcpu-hour", "9", upDay.Add(-time.Hour)),
		childRec,
	)
	got, err := st.UplinkLines(ctx, upDay, next.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("lines: %v", err)
	}
	want := map[string]string{
		"2026-09-20": "k8s.mem_gb gib-hour 4|k8s.pvc_gb gib-hour 10|k8s.vcpu vcpu-hour 3.75",
		"2026-09-21": "k8s.vcpu vcpu-hour 0.5",
	}
	if len(got) != len(want) {
		t.Fatalf("lines hold %d days (%v); want %d", len(got), got, len(want))
	}
	for day, w := range want {
		parts := []string{}
		for _, l := range got[day] {
			parts = append(parts, l.SKU+" "+l.Unit+" "+string(l.Quantity))
		}
		if strings.Join(parts, "|") != w {
			t.Errorf("lines of %s = %v; want %s", day, parts, w)
		}
	}

	// A total below zero cannot be stated.
	neg := upDay.Add(5 * 24 * time.Hour)
	upWrite(t, st, upUsage(a, "pod-1", store.SKUVCPU, "vcpu-hour", "1", neg), upUsage(b, "pod-9", store.SKUVCPU, "vcpu-hour", "-3", neg))
	if _, err := st.UplinkLines(ctx, neg, neg.Add(24*time.Hour)); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("a total below zero = %v; want ErrInvalid", err)
	}
	// Nor can one SKU measured in two units.
	two := upDay.Add(7 * 24 * time.Hour)
	upWrite(t, st, upUsage(a, "pod-1", store.SKUMem, "gib-hour", "1", two), upUsage(b, "pod-2", store.SKUMem, "gb-hour", "1", two))
	if _, err := st.UplinkLines(ctx, two, two.Add(24*time.Hour)); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("one SKU in two units = %v; want ErrInvalid", err)
	}
	// A non-platform SKU below zero is not stated, so it refuses nothing.
	other := upDay.Add(9 * 24 * time.Hour)
	upWrite(t, st, upUsage(a, "vm-1", "ecs.s6.large.2", "instance-hour", "-1", other))
	if lines, err := st.UplinkLines(ctx, other, other.Add(24*time.Hour)); err != nil || len(lines) != 0 {
		t.Errorf("a day of other SKUs only = %v %v; want no lines", lines, err)
	}
}

// Each change of a day's lines takes the next revision and one outbox
// document; the same lines take nothing; what the parent answers moves the
// day on.
func TestIntegrationUplinkQueueTakesRevisions(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	calls := 0
	build := upDoc(&calls)
	if _, err := st.QueueUplinkStatement(ctx, upDay.Add(time.Hour), "h1", build); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("a day not at midnight = %v; want ErrInvalid", err)
	}
	if _, err := st.QueueUplinkStatement(ctx, upDay, "", build); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("a day without a hash = %v; want ErrInvalid", err)
	}
	queue := func(hash string) store.UplinkQueued {
		t.Helper()
		q, err := st.QueueUplinkStatement(ctx, upDay, hash, build)
		if err != nil {
			t.Fatalf("queue %s: %v", hash, err)
		}
		return q
	}
	if q := queue("h1"); q != (store.UplinkQueued{Revision: 1, Queued: true}) || calls != 1 {
		t.Fatalf("first queue = %+v after %d builds; want revision 1 queued", q, calls)
	}
	if q := queue("h1"); q != (store.UplinkQueued{Revision: 1}) || calls != 1 {
		t.Fatalf("the same lines again = %+v after %d builds; want revision 1, nothing queued", q, calls)
	}
	if q := queue("h2"); q != (store.UplinkQueued{Revision: 2, Queued: true}) {
		t.Fatalf("changed lines = %+v; want revision 2 queued", q)
	}
	if keys := upOutboxKeys(t, st); strings.Join(keys, ",") != "2026-09-20/1,2026-09-20/2" {
		t.Fatalf("outbox keys = %v; want one document per revision", keys)
	}
	var doc string
	if err := st.DB().QueryRowContext(ctx, `SELECT document->>'revision' FROM commercial_outbox WHERE idempotency_key = '2026-09-20/2'`).Scan(&doc); err != nil || doc != "2" {
		t.Fatalf("the document of revision 2 names revision %q (%v)", doc, err)
	}
	if _, err := st.QueueUplinkStatement(ctx, upDay, "h9", func(int) ([]byte, error) { return nil, errors.New("no build") }); err == nil {
		t.Fatal("a build that fails queued the day")
	}
	if d := upHeld(t, st)["2026-09-20"]; d.Revision != 2 || d.AcceptedAt != nil || d.Closed {
		t.Fatalf("after a failed build the day = %+v; want revision 2, not accepted", d)
	}

	// The parent takes an old revision: nothing; the queued one: accepted.
	if err := st.UplinkAccepted(ctx, upDay, 1); err != nil {
		t.Fatal(err)
	}
	if d := upHeld(t, st)["2026-09-20"]; d.AcceptedAt != nil {
		t.Fatalf("revision 1 accepted after revision 2 was queued marked the day accepted: %+v", d)
	}
	if err := st.UplinkAccepted(ctx, upDay, 2); err != nil {
		t.Fatal(err)
	}
	if d := upHeld(t, st)["2026-09-20"]; d.AcceptedAt == nil {
		t.Fatalf("revision 2 accepted left the day unaccepted: %+v", d)
	}
	if q := queue("h3"); q.Revision != 3 || upHeld(t, st)["2026-09-20"].AcceptedAt != nil {
		t.Fatalf("a new revision = %+v; want revision 3 and the day not accepted until the parent takes it", q)
	}

	// The parent holds revision 5: a refusal of revision 2 is older than the
	// one queued since and changes nothing; of revision 3 it moves the day
	// to 5 and the next queue sends 6, even with the same lines.
	if changed, err := st.UplinkStale(ctx, upDay, 2, 5); err != nil || changed {
		t.Fatalf("stale refusal of an older revision = %v %v; want no change", changed, err)
	}
	if changed, err := st.UplinkStale(ctx, upDay, 3, 5); err != nil || !changed {
		t.Fatalf("stale refusal of the queued revision = %v %v; want a change", changed, err)
	}
	if d := upHeld(t, st)["2026-09-20"]; d.Revision != 5 {
		t.Fatalf("after the stale refusal the day holds revision %d; want 5", d.Revision)
	}
	if q := queue("h3"); q != (store.UplinkQueued{Revision: 6, Queued: true}) {
		t.Fatalf("queue after the stale refusal = %+v; want revision 6 queued", q)
	}

	// The parent closed the day: recorded once, and nothing is queued or
	// moved after it.
	if flipped, err := st.UplinkClosed(ctx, upDay); err != nil || !flipped {
		t.Fatalf("closed = %v %v; want flipped", flipped, err)
	}
	if flipped, err := st.UplinkClosed(ctx, upDay); err != nil || flipped {
		t.Fatalf("closed again = %v %v; want no flip", flipped, err)
	}
	if _, err := st.QueueUplinkStatement(ctx, upDay, "h4", build); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("queue a closed day = %v; want ErrConflict", err)
	}
	if changed, err := st.UplinkStale(ctx, upDay, 6, 9); err != nil || changed {
		t.Fatalf("stale refusal of a closed day = %v %v; want no change", changed, err)
	}
	if closedMissing, err := st.UplinkClosed(ctx, upDay.Add(-48*time.Hour)); err != nil || closedMissing {
		t.Fatalf("closing a day never reported = %v %v; want no flip", closedMissing, err)
	}

	// Days are listed latest first.
	earlier := upDay.Add(-24 * time.Hour)
	if _, err := st.QueueUplinkStatement(ctx, earlier, "e1", build); err != nil {
		t.Fatal(err)
	}
	days, err := st.ListUplinkDays(ctx, 0)
	if err != nil || len(days) != 2 || days[0].Day != "2026-09-20" || days[1].Day != "2026-09-19" || !days[0].Closed || days[0].Revision != 6 {
		t.Fatalf("days = %+v %v; want 2026-09-20 (closed, revision 6) then 2026-09-19", days, err)
	}
	if days, err := st.ListUplinkDays(ctx, 1); err != nil || len(days) != 1 {
		t.Fatalf("days with a limit of 1 = %+v %v", days, err)
	}
}

// The usage statements have their own lane. A document the parent refused
// for good leaves it but stays undelivered with the refusal kept, so the
// outbox shows it and a Retry can send it again; one the parent holds a
// newer revision of is closed as superseded.
func TestIntegrationUplinkOutboxLaneAndClose(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	calls := 0
	if _, err := st.QueueUplinkStatement(ctx, upDay, "h1", upDoc(&calls)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO commercial_outbox (doc_type, idempotency_key, document) VALUES ('invoice', 'inv-1', '{}')`); err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(time.Minute)
	lane, err := st.DueUplinkOutbox(ctx, soon, 0)
	if err != nil || len(lane) != 1 || lane[0].DocType != store.OutboxUsageStatement || lane[0].IdempotencyKey != "2026-09-20/1" || len(lane[0].Document) == 0 {
		t.Fatalf("the usage lane = %+v %v; want the one usage statement with its document", lane, err)
	}
	if all, err := st.DueOutbox(ctx, soon, 0); err != nil || len(all) != 2 {
		t.Fatalf("the whole outbox = %d entries %v; want 2", len(all), err)
	}
	if early, err := st.DueUplinkOutbox(ctx, time.Now().Add(-time.Hour), 0); err != nil || len(early) != 0 {
		t.Fatalf("the usage lane before the document is due = %+v %v; want none", early, err)
	}

	refusal := strings.Repeat("a", 1999) + "é and more"
	id := lane[0].ID
	if err := st.CloseOutboxEntry(ctx, id, refusal); err != nil {
		t.Fatalf("close: %v", err)
	}
	e, err := st.GetOutboxEntry(ctx, id)
	if err != nil || e.DeliveredAt != nil || e.Attempts != 1 || e.ExternalRef != "" || !e.NextAttemptAt.Equal(store.OutboxNeverDue) {
		t.Fatalf("refused entry = %+v %v; want undelivered after one attempt, never due again", e, err)
	}
	if !utf8.ValidString(e.LastError) || len(e.LastError) > 2000 || !strings.HasPrefix(e.LastError, strings.Repeat("a", 1999)) {
		t.Fatalf("the refusal kept is %d bytes, valid %v; want the first 2000 bytes cut on a character", len(e.LastError), utf8.ValidString(e.LastError))
	}
	if lane, err := st.DueUplinkOutbox(ctx, soon, 0); err != nil || len(lane) != 0 {
		t.Fatalf("the usage lane after the refusal = %+v %v; want empty", lane, err)
	}
	// The refused row stays on the outbox's pending view with its reason,
	// which is what the Failed figure and the default view count.
	if pending, err := st.ListOutbox(ctx, true, 0); err != nil || !hasRefused(pending, id, e.LastError) {
		t.Fatalf("the pending view after the refusal = %+v %v; want the refused row with its reason", pending, err)
	}
	if err := st.CloseOutboxEntry(ctx, id, "a second refusal"); err != nil {
		t.Fatal(err)
	}
	if again, _ := st.GetOutboxEntry(ctx, id); again.LastError != e.LastError || again.Attempts != 1 {
		t.Fatalf("refusing a refused entry changed it: %+v", again)
	}
	if _, err := st.RequeueOutbox(ctx, id); err != nil {
		t.Fatalf("retry of a refused document = %v; want it due again", err)
	}
	if lane, err := st.DueUplinkOutbox(ctx, soon, 0); err != nil || len(lane) != 1 {
		t.Fatalf("the usage lane after a retry = %+v %v; want the row back", lane, err)
	}

	// A newer revision at the parent closes the row as superseded: done,
	// with no error, off the pending view, and not a failure to retry.
	if err := st.SupersedeOutboxEntry(ctx, id, "the parent holds revision 4"); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	s, err := st.GetOutboxEntry(ctx, id)
	if err != nil || s.DeliveredAt == nil || s.LastError != "" || s.ExternalRef != store.OutboxSuperseded+"the parent holds revision 4" || s.Attempts != 2 {
		t.Fatalf("superseded entry = %+v %v; want closed with no error and the reason in its reference", s, err)
	}
	if pending, err := st.ListOutbox(ctx, true, 0); err != nil || len(pending) != 1 || pending[0].ID == id {
		t.Fatalf("the pending view after the supersede = %+v %v; want only the invoice", pending, err)
	}
	if _, err := st.RequeueOutbox(ctx, id); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("retry of a superseded document = %v; want ErrConflict", err)
	}
}

func hasRefused(entries []store.OutboxEntry, id int64, refusal string) bool {
	for _, e := range entries {
		if e.ID == id {
			return e.DeliveredAt == nil && e.LastError == refusal
		}
	}
	return false
}
