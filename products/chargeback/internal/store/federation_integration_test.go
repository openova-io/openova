package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// childID is the instance id of the child the tests take statements from.
const childID = "0b6f3c7e-2d1a-4f6e-9c3b-5a7d8e9f0a1b"

// childDay is the day of the statements the tests send.
var childDay = time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)

func mkInstanceSource(t *testing.T, st *store.Store, customerID, instanceID string) store.CostSource {
	t.Helper()
	src, created, err := st.CreateInstanceSource(context.Background(), customerID, instanceID, store.LinkModePush, "", []byte("sealed"))
	if err != nil || !created {
		t.Fatalf("create the instance source = %v created %v; want created", err, created)
	}
	return src
}

func statement(src store.CostSource, revision int, hash string, lines ...store.InstanceStatementLine) store.InstanceStatement {
	return store.InstanceStatement{SourceID: src.ID, InstanceID: src.ProjectID, Day: childDay, Revision: revision, BodyHash: hash, Lines: lines}
}

func line(sku, quantity string) store.InstanceStatementLine {
	return store.InstanceStatementLine{SKU: sku, Unit: "hour", Quantity: store.Decimal(quantity)}
}

// usageOf maps each SKU of the child's records to its quantity.
func usageOf(t *testing.T, st *store.Store, src store.CostSource) map[string]string {
	t.Helper()
	recs, err := st.ListUsageRecords(context.Background(), src.ID, "instance:"+src.ProjectID)
	if err != nil {
		t.Fatalf("list usage: %v", err)
	}
	out := map[string]string{}
	for _, r := range recs {
		if r.CustomerID != src.CustomerID || r.ResourceKind != store.SourceKindBSSInstance || !r.WindowStart.Equal(childDay) || !r.WindowEnd.Equal(childDay.Add(24*time.Hour)) {
			t.Fatalf("record %+v is not the child's day", r)
		}
		out[r.SKU] = string(r.Quantity)
	}
	return out
}

func storedStatus(t *testing.T, st *store.Store, sourceID string) string {
	t.Helper()
	var status string
	if err := st.DB().QueryRowContext(context.Background(), `SELECT status FROM cost_sources WHERE id = $1`, sourceID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// The identity is written once: running the migrations again keeps it.
func TestIntegrationInstanceIdentityStaysAcrossMigrate(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	first, err := st.InstanceID(ctx)
	if err != nil || !store.ValidInstanceID(first) {
		t.Fatalf("instance id = %q %v; want a UUID in lower case", first, err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate again: %v", err)
	}
	again, err := st.InstanceID(ctx)
	if err != nil || again != first {
		t.Fatalf("instance id after a second migrate = %q %v; want %q", again, err, first)
	}
	var rows int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM instance_identity`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("instance_identity holds %d rows (%v); want 1", rows, err)
	}
}

func TestIntegrationCreateInstanceSource(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	acme, bravo := mkCustomer(t, st, "acme"), mkCustomer(t, st, "bravo")

	src, created, err := st.CreateInstanceSource(ctx, acme.ID, childID, store.LinkModePush, "", []byte("sealed-1"))
	if err != nil || !created {
		t.Fatalf("create = %v created %v; want created", err, created)
	}
	if src.Kind != store.SourceKindBSSInstance || src.ProjectID != childID || src.LinkMode != store.LinkModePush || src.Status != "pending" || src.CredentialID == nil {
		t.Fatalf("created source = %+v; want a pending push source of the child with a credential", src)
	}
	var kind, key string
	var sealed []byte
	if err := st.DB().QueryRowContext(ctx, `SELECT kind, access_key, secret_key_enc FROM credentials WHERE id = $1`, *src.CredentialID).Scan(&kind, &key, &sealed); err != nil {
		t.Fatal(err)
	}
	if kind != "hmac" || key != childID || string(sealed) != "sealed-1" {
		t.Fatalf("credential = %s %s %q; want the sealed link secret of kind hmac", kind, key, sealed)
	}

	again, created, err := st.CreateInstanceSource(ctx, acme.ID, childID, store.LinkModePush, "", []byte("sealed-2"))
	if err != nil || created || again.ID != src.ID || again.CredentialID == nil || *again.CredentialID != *src.CredentialID {
		t.Fatalf("create again = %+v created %v %v; want the same source and credential", again, created, err)
	}
	var creds int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM credentials WHERE kind = 'hmac'`).Scan(&creds); err != nil || creds != 1 {
		t.Fatalf("%d link secrets stored (%v); want the first one only", creds, err)
	}

	if _, _, err := st.CreateInstanceSource(ctx, bravo.ID, childID, store.LinkModePush, "", []byte("sealed-3")); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("another customer's source of the same child = %v; want ErrConflict", err)
	}
	for _, bad := range []string{"not-a-uuid", "0B6F3C7E-2D1A-4F6E-9C3B-5A7D8E9F0A1B", ""} {
		if _, _, err := st.CreateInstanceSource(ctx, acme.ID, bad, store.LinkModePush, "", []byte("s")); !errors.Is(err, store.ErrInvalid) {
			t.Fatalf("instance id %q = %v; want ErrInvalid", bad, err)
		}
	}
	if _, _, err := st.CreateInstanceSource(ctx, acme.ID, "1b6f3c7e-2d1a-4f6e-9c3b-5a7d8e9f0a1b", "pull", "", []byte("s")); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("link mode pull = %v; want ErrInvalid", err)
	}
	if _, _, err := st.CreateInstanceSource(ctx, acme.ID, "1b6f3c7e-2d1a-4f6e-9c3b-5a7d8e9f0a1b", store.LinkModePush, "", nil); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("push without a secret = %v; want ErrInvalid", err)
	}
	none, created, err := st.CreateInstanceSource(ctx, bravo.ID, "1b6f3c7e-2d1a-4f6e-9c3b-5a7d8e9f0a1b", store.LinkModeNone, "", nil)
	if err != nil || !created || none.LinkMode != store.LinkModeNone || none.CredentialID != nil {
		t.Fatalf("link mode none = %+v created %v %v; want a source without a credential", none, created, err)
	}
	found, err := st.FindInstanceSource(ctx, childID)
	if err != nil || found.ID != src.ID {
		t.Fatalf("find the child = %+v %v; want %s", found, err, src.ID)
	}
	if _, err := st.FindInstanceSource(ctx, "2b6f3c7e-2d1a-4f6e-9c3b-5a7d8e9f0a1b"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("find an unknown child = %v; want ErrNotFound", err)
	}
}

func TestIntegrationAcceptInstanceStatementRevisions(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	acme := mkCustomer(t, st, "acme")
	src := mkInstanceSource(t, st, acme.ID, childID)

	got, err := st.AcceptInstanceStatement(ctx, statement(src, 1, "h1", line("vcpu-hours", "12.5"), line("memory-gib-hours", "48")))
	if err != nil || got.Duplicate || got.Lines != 2 || got.ReplacedRevision != 0 {
		t.Fatalf("revision 1 = %+v %v; want 2 lines taken", got, err)
	}
	if u := usageOf(t, st, src); len(u) != 2 || u["vcpu-hours"] != "12.500000" || u["memory-gib-hours"] != "48.000000" {
		t.Fatalf("usage after revision 1 = %v", u)
	}
	if s, err := st.GetSource(ctx, store.OperatorScope, src.ID); err != nil || s.Status != "verified" || s.LastCollectedAt == nil {
		t.Fatalf("source after a statement = %+v %v; want verified and collected", s, err)
	}

	if got, err := st.AcceptInstanceStatement(ctx, statement(src, 1, "h1", line("vcpu-hours", "12.5"), line("memory-gib-hours", "48"))); err != nil || !got.Duplicate || got.ReplacedRevision != 1 {
		t.Fatalf("revision 1 again = %+v %v; want a duplicate", got, err)
	}
	var stale *store.StaleRevisionError
	if _, err := st.AcceptInstanceStatement(ctx, statement(src, 1, "other", line("vcpu-hours", "99"))); !errors.As(err, &stale) || stale.Current != 1 || !errors.Is(err, store.ErrConflict) {
		t.Fatalf("revision 1 with another body = %v; want a stale revision at 1", err)
	}

	if got, err := st.AcceptInstanceStatement(ctx, statement(src, 3, "h3", line("vcpu-hours", "13"))); err != nil || got.Duplicate || got.Lines != 1 || got.ReplacedRevision != 1 {
		t.Fatalf("revision 3 = %+v %v; want it to replace revision 1", got, err)
	}
	if u := usageOf(t, st, src); len(u) != 1 || u["vcpu-hours"] != "13.000000" {
		t.Fatalf("usage after revision 3 = %v; want the changed quantity and the dropped SKU gone", u)
	}
	if _, err := st.AcceptInstanceStatement(ctx, statement(src, 2, "h2", line("vcpu-hours", "1"))); !errors.As(err, &stale) || stale.Current != 3 {
		t.Fatalf("revision 2 after 3 = %v; want a stale revision at 3", err)
	}
	if u := usageOf(t, st, src); len(u) != 1 || u["vcpu-hours"] != "13.000000" {
		t.Fatalf("usage after a refused revision = %v; want revision 3 kept", u)
	}

	// An empty statement is a day with no usage: it clears the day.
	if got, err := st.AcceptInstanceStatement(ctx, statement(src, 4, "h4")); err != nil || got.Lines != 0 || got.ReplacedRevision != 3 {
		t.Fatalf("an empty revision 4 = %+v %v", got, err)
	}
	if n, err := st.UsageCount(ctx, src.ID); err != nil || n != 0 {
		t.Fatalf("records after an empty revision = %d %v; want 0", n, err)
	}

	other := statement(src, 5, "h5", line("vcpu-hours", "1"))
	other.InstanceID = "2b6f3c7e-2d1a-4f6e-9c3b-5a7d8e9f0a1b"
	if _, err := st.AcceptInstanceStatement(ctx, other); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a statement of another instance into this source = %v; want ErrNotFound", err)
	}
	cloud := mkSource(t, st, acme.ID, childID)
	wrongKind := statement(src, 5, "h5", line("vcpu-hours", "1"))
	wrongKind.SourceID = cloud.ID
	if _, err := st.AcceptInstanceStatement(ctx, wrongKind); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a statement into a cloud source = %v; want ErrNotFound", err)
	}
	if _, err := st.SetSourceDisabled(ctx, src.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcceptInstanceStatement(ctx, statement(src, 5, "h5", line("vcpu-hours", "1"))); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a statement into a disabled source = %v; want ErrNotFound", err)
	}
	if n, err := st.UsageCount(ctx, cloud.ID); err != nil || n != 0 {
		t.Fatalf("the cloud source holds %d records (%v); want 0", n, err)
	}
	var rev int
	if err := st.DB().QueryRowContext(ctx, `SELECT revision FROM instance_statements WHERE source_id = $1`, src.ID).Scan(&rev); err != nil || rev != 4 {
		t.Fatalf("held revision = %d %v; want 4", rev, err)
	}
	for _, bad := range []store.InstanceStatement{
		statement(src, 0, "h", line("a", "1")),
		statement(src, 6, "", line("a", "1")),
		statement(src, 6, "h", line("a", "1"), line("a", "2")),
		{SourceID: src.ID, InstanceID: childID, Day: childDay.Add(time.Hour), Revision: 6, BodyHash: "h"},
	} {
		if _, err := st.AcceptInstanceStatement(ctx, bad); !errors.Is(err, store.ErrInvalid) {
			t.Fatalf("statement %+v = %v; want ErrInvalid", bad, err)
		}
	}
}

func TestIntegrationAcceptInstanceStatementPeriodClosed(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	db := st.DB()
	acme := mkCustomer(t, st, "acme")
	src := mkInstanceSource(t, st, acme.ID, childID)
	if _, err := st.AcceptInstanceStatement(ctx, statement(src, 1, "h1", line("vcpu-hours", "1"))); err != nil {
		t.Fatal(err)
	}
	setStatement := func(status string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `DELETE FROM statements`); err != nil {
			t.Fatal(err)
		}
		if status == "" {
			return
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO statements (customer_id, period_start, period_end, currency, subtotal, tax_rate, tax, total, status, issued_at)
			VALUES ($1, '2026-09-01', '2026-09-30', 'OMR', 1, 0, 0, 1, $2, now())`, acme.ID, status); err != nil {
			t.Fatalf("insert a %s statement: %v", status, err)
		}
	}

	rev := 2
	for _, status := range []string{"issued", "sent", "paid", "cancelled"} {
		setStatement(status)
		var closed *store.PeriodClosedError
		if _, err := st.AcceptInstanceStatement(ctx, statement(src, rev, "changed", line("vcpu-hours", "9"))); !errors.As(err, &closed) || closed.IssuedThrough != "2026-09-30" || !errors.Is(err, store.ErrConflict) {
			t.Fatalf("a day a %s statement covers = %v; want closed through 2026-09-30", status, err)
		}
		if got, err := st.AcceptInstanceStatement(ctx, statement(src, 1, "h1", line("vcpu-hours", "1"))); err != nil || !got.Duplicate {
			t.Fatalf("the held revision again after a %s statement = %+v %v; want a duplicate", status, got, err)
		}
		// A closed day answers period-closed before stale-revision.
		if _, err := st.AcceptInstanceStatement(ctx, statement(src, 1, "other", line("vcpu-hours", "7"))); !errors.As(err, &closed) {
			t.Fatalf("the held revision changed on a day a %s statement covers = %v; want closed", status, err)
		}
	}
	if u := usageOf(t, st, src); u["vcpu-hours"] != "1.000000" {
		t.Fatalf("billed usage = %v; want it kept as billed", u)
	}

	setStatement("draft")
	if got, err := st.AcceptInstanceStatement(ctx, statement(src, rev, "h2", line("vcpu-hours", "2"))); err != nil || got.ReplacedRevision != 1 {
		t.Fatalf("a day only a draft covers = %+v %v; want it taken", got, err)
	}
	rev++

	// Only a statement of this customer that covers the day closes it.
	bravo := mkCustomer(t, st, "bravo")
	setStatement("")
	if _, err := db.ExecContext(ctx, `INSERT INTO statements (customer_id, period_start, period_end, currency, subtotal, tax_rate, tax, total, status, issued_at)
		VALUES ($1, '2026-09-01', '2026-09-30', 'OMR', 1, 0, 0, 1, 'issued', now()), ($2, '2026-09-01', '2026-09-13', 'OMR', 1, 0, 0, 1, 'issued', now()),
		($2, '2026-09-15', '2026-09-30', 'OMR', 1, 0, 0, 1, 'issued', now())`, bravo.ID, acme.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := st.AcceptInstanceStatement(ctx, statement(src, rev, "h-open", line("vcpu-hours", "5"))); err != nil || got.ReplacedRevision != 2 {
		t.Fatalf("a day only another customer's statement covers = %+v %v; want it taken", got, err)
	}
	rev++

	setStatement("")
	if _, err := db.ExecContext(ctx, `INSERT INTO finance_periods (period, status) VALUES ('2026-09', 'closed')`); err != nil {
		t.Fatal(err)
	}
	var closed *store.PeriodClosedError
	if _, err := st.AcceptInstanceStatement(ctx, statement(src, rev, "h3", line("vcpu-hours", "3"))); !errors.As(err, &closed) || closed.ClosedMonth != "2026-09" || closed.IssuedThrough != "" {
		t.Fatalf("a day of a closed month = %v; want the month closed", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO finance_periods (period, status) VALUES ('2026-10', 'closed')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE finance_periods SET status = 'reopened' WHERE period = '2026-09'`); err != nil {
		t.Fatal(err)
	}
	if got, err := st.AcceptInstanceStatement(ctx, statement(src, rev, "h3", line("vcpu-hours", "3"))); err != nil || got.ReplacedRevision != 3 {
		t.Fatalf("a day of a reopened month = %+v %v; want it taken", got, err)
	}
	if u := usageOf(t, st, src); u["vcpu-hours"] != "3.000000" {
		t.Fatalf("usage = %v; want revision 3", u)
	}
}

func TestIntegrationAcceptInstanceStatementBusy(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	acme := mkCustomer(t, st, "acme")
	src := mkInstanceSource(t, st, acme.ID, childID)

	tx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, store.UsageImportLockKey, src.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcceptInstanceStatement(ctx, statement(src, 1, "h1", line("vcpu-hours", "1"))); !errors.Is(err, store.ErrBusy) {
		t.Fatalf("a statement into a held source = %v; want ErrBusy", err)
	}
	if n, err := st.UsageCount(ctx, src.ID); err != nil || n != 0 {
		t.Fatalf("a refused statement left %d records (%v); want 0", n, err)
	}
	var held int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM instance_statements`).Scan(&held); err != nil || held != 0 {
		t.Fatalf("a refused statement left %d revisions (%v); want 0", held, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got, err := st.AcceptInstanceStatement(ctx, statement(src, 1, "h1", line("vcpu-hours", "1"))); err != nil || got.Lines != 1 {
		t.Fatalf("the statement after the hold ended = %+v %v; want it taken", got, err)
	}

	// A disable that commits while a statement waits on the source wins: the
	// statement is refused and the source stays disabled.
	off, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = off.Rollback() }()
	if _, err := off.ExecContext(ctx, `UPDATE cost_sources SET status = 'disabled' WHERE id = $1`, src.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := st.AcceptInstanceStatement(ctx, statement(src, 2, "h2", line("vcpu-hours", "2")))
		done <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var waiting int
		if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%cost_sources%'`).
			Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the statement never waited on the source being disabled")
		}
	}
	if err := off.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a statement that waited on a disable = %v; want ErrNotFound", err)
	}
	if got := storedStatus(t, st, src.ID); got != store.StatusDisabled {
		t.Fatalf("status after the disable and the statement = %s; want disabled", got)
	}
	if u := usageOf(t, st, src); u["vcpu-hours"] != "1.000000" {
		t.Fatalf("usage = %v; want revision 1 kept", u)
	}
}

// The same revision sent twice at once is taken once; the other is told it
// is a duplicate.
func TestIntegrationAcceptInstanceStatementConcurrentSameRevision(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	acme := mkCustomer(t, st, "acme")
	src := mkInstanceSource(t, st, acme.ID, childID)

	var wg sync.WaitGroup
	results := make([]store.StatementAcceptance, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = st.AcceptInstanceStatement(ctx, statement(src, 1, "h1", line("vcpu-hours", "4"), line("disk-gb-hours", "2")))
		}(i)
	}
	close(start)
	wg.Wait()
	duplicates := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("statement %d = %v", i, errs[i])
		}
		if results[i].Duplicate {
			duplicates++
		}
	}
	if duplicates != 1 {
		t.Fatalf("results %+v; want one taken and one duplicate", results)
	}
	if n, err := st.UsageCount(ctx, src.ID); err != nil || n != 2 {
		t.Fatalf("%d records (%v); want the day once", n, err)
	}
}

func TestIntegrationInstanceSourceStaleAfter48Hours(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	acme := mkCustomer(t, st, "acme")
	push := mkInstanceSource(t, st, acme.ID, childID)
	none, _, err := st.CreateInstanceSource(ctx, acme.ID, "1b6f3c7e-2d1a-4f6e-9c3b-5a7d8e9f0a1b", store.LinkModeNone, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	off := mkInstanceSource(t, st, acme.ID, "2b6f3c7e-2d1a-4f6e-9c3b-5a7d8e9f0a1b")
	if _, err := st.SetSourceDisabled(ctx, off.ID, true); err != nil {
		t.Fatal(err)
	}
	statusOf := func(id string) string {
		t.Helper()
		s, err := st.GetSource(ctx, store.OperatorScope, id)
		if err != nil {
			t.Fatal(err)
		}
		return s.Status
	}

	now := time.Now().UTC()
	st.SetClock(func() time.Time { return now.Add(47 * time.Hour) })
	if got := statusOf(push.ID); got != "pending" {
		t.Fatalf("a push source after 47 hours = %s; want pending", got)
	}
	st.SetClock(func() time.Time { return now.Add(49 * time.Hour) })
	if got := statusOf(push.ID); got != store.StatusStale {
		t.Fatalf("a push source after 49 hours = %s; want stale", got)
	}
	if got := storedStatus(t, st, push.ID); got != "pending" {
		t.Fatalf("stored status = %s; want pending, the stale status is only read", got)
	}
	if got := statusOf(none.ID); got != "pending" {
		t.Fatalf("a source of link mode none after 49 hours = %s; want pending", got)
	}
	if got := statusOf(off.ID); got != store.StatusDisabled {
		t.Fatalf("a disabled source after 49 hours = %s; want disabled", got)
	}
	listed, err := st.ListSources(ctx, store.OperatorScope, acme.ID)
	if err != nil {
		t.Fatal(err)
	}
	listedStatus := ""
	for _, s := range listed {
		if s.ID == push.ID {
			listedStatus = s.Status
		}
	}
	if listedStatus != store.StatusStale {
		t.Fatalf("listed push source = %q; want stale", listedStatus)
	}

	if _, err := st.AcceptInstanceStatement(ctx, statement(push, 1, "h1", line("vcpu-hours", "1"))); err != nil {
		t.Fatal(err)
	}
	if got := statusOf(push.ID); got != "verified" {
		t.Fatalf("a stale source after a statement = %s; want verified", got)
	}
	st.SetClock(func() time.Time { return now.Add(98 * time.Hour) })
	if got := statusOf(push.ID); got != store.StatusStale {
		t.Fatalf("a verified source 49 hours after its last statement = %s; want stale", got)
	}
}
