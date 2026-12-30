package offerpub

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/offer"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// published is what the database holds of the publications: the versions of
// offer_versions and the events of Subject in event_outbox, in order.
func published(t *testing.T, st *store.Store) (versions []int64, events []Event) {
	t.Helper()
	ctx := context.Background()
	rows, err := st.DB().QueryContext(ctx, `SELECT v.version, v.content_hash, e.payload FROM offer_versions v
		FULL JOIN event_outbox e ON (e.payload->>'version')::bigint = v.version AND e.subject = $1 ORDER BY v.version`, Subject)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var v *int64
		var hash *string
		var payload []byte
		if err := rows.Scan(&v, &hash, &payload); err != nil {
			t.Fatal(err)
		}
		var ev Event
		if v == nil || payload == nil || json.Unmarshal(payload, &ev) != nil || ev.Version != *v || ev.ContentHash != *hash {
			t.Fatalf("a version without its event, or an event without its version: version %v, payload %s", v, payload)
		}
		versions, events = append(versions, *v), append(events, ev)
	}
	return versions, events
}

// TestPublishIfChanged_RealStore publishes the plans book of the engine's
// default offer against the database: a version and its event are written
// together, a retry and a restart publish nothing twice, a change is
// published as the next version, an incomplete package publishes nothing and
// raises the gauge, and publishers running at once write one version.
func TestPublishIfChanged_RealStore(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	o, err := offer.Default()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureDefaultOffer(ctx, o, "test"); err != nil {
		t.Fatal(err)
	}
	pb, err := st.GetPriceBookByName(ctx, store.PlanBookName)
	if err != nil {
		t.Fatal(err)
	}
	reg := metrics.New()
	at := time.Date(2026, 12, 5, 0, 5, 0, 0, time.UTC)
	p := &Publisher{Store: st, Seller: "t01.omani.works", Metrics: reg, Now: func() time.Time { return at }}
	publish := func(p *Publisher, want int64, refused string) {
		t.Helper()
		r, err := p.PublishIfChanged(ctx)
		if err != nil || r.Version != want || r.Refused != refused {
			t.Fatalf("PublishIfChanged = %+v, %v; want version %d, refused %q", r, err, want, refused)
		}
		if g := reg.Get(IncompleteGauge, nil); g != map[bool]float64{true: 1, false: 0}[refused != ""] {
			t.Fatalf("%s = %v after %+v", IncompleteGauge, g, r)
		}
	}
	publish(p, 1, "")
	publish(p, 0, "")                                                              // a retry
	publish(&Publisher{Store: st, Seller: "t01.omani.works", Metrics: reg}, 0, "") // a restart
	versions, events := published(t, st)
	if len(versions) != 1 {
		t.Fatalf("versions %v after a publication, a retry and a restart; want [1]", versions)
	}
	var doc Document
	if err := json.Unmarshal(events[0].Document, &doc); err != nil || doc.Version == nil || *doc.Version != 1 || doc.PublishedAt != "2026-12-05T00:05:00Z" ||
		doc.Seller != "t01.omani.works" || doc.ContentHash != events[0].ContentHash || len(doc.Packages) != 4 {
		t.Fatalf("event 1 carries %+v (%v)", doc, err)
	}

	price := store.Decimal("0.00341233") // plan.s, 2.491 a month
	if _, err := st.UpdatePriceItem(ctx, pb.ID, "plan.s", store.PriceItemPatch{UnitPrice: &price}); err != nil {
		t.Fatal(err)
	}
	publish(p, 2, "")
	_, events = published(t, st)
	if err := json.Unmarshal(events[1].Document, &doc); err != nil || doc.Packages[0].SKU != "plan.s" || doc.Packages[0].PriceMonth != "2.491" {
		t.Fatalf("event 2 carries the packages %+v (%v); want plan.s at 2.491", doc.Packages, err)
	}

	one, two := store.Decimal("1"), store.Decimal("2")
	if _, err := st.PutPackageSettings(ctx, pb.ID, "plan.s", store.PackageSettingsInput{VCPU: &one, MemoryGB: &two}); err != nil {
		t.Fatal(err)
	}
	publish(p, 0, "package plan.s has no disk_gb greater than zero")
	disk := store.Decimal("25")
	if _, err := st.PutPackageSettings(ctx, pb.ID, "plan.s", store.PackageSettingsInput{VCPU: &one, MemoryGB: &two, DiskGB: &disk}); err != nil {
		t.Fatal(err)
	}
	publish(p, 3, "")

	price = "0.00341096"
	if _, err := st.UpdatePriceItem(ctx, pb.ID, "plan.s", store.PriceItemPatch{UnitPrice: &price}); err != nil {
		t.Fatal(err)
	}
	// Forty writers at once, more than the pool's 16 connections, on two replicas' publishers.
	replicas := []*Publisher{{Store: st, Seller: "t01.omani.works", Metrics: reg}, {Store: st, Seller: "t01.omani.works", Metrics: reg}}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var wg sync.WaitGroup
	results := make(chan Result, 40)
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := replicas[i%2].PublishIfChanged(ctx)
			if err != nil {
				t.Errorf("a writer of forty at once: %v", err)
			}
			results <- r
		}()
	}
	wg.Wait()
	close(results)
	wrote := 0
	for r := range results {
		if r.Version != 0 {
			wrote++
		}
	}
	if versions, _ = published(t, st); wrote != 1 || len(versions) != 4 {
		t.Fatalf("forty writers at once wrote %d versions, the table holds %v; want 1 and [1 2 3 4]", wrote, versions)
	}
}

// TestPublishIfChanged_NoBook: an engine without the plans book publishes
// nothing and says why.
func TestPublishIfChanged_NoBook(t *testing.T) {
	st := testdb.Open(t)
	reg := metrics.New()
	r, err := (&Publisher{Store: st, Seller: "t01.omani.works", Metrics: reg}).PublishIfChanged(context.Background())
	if err != nil || r.Version != 0 || r.Refused != "there is no price book named "+store.PlanBookName || reg.Get(IncompleteGauge, nil) != 1 {
		t.Fatalf("PublishIfChanged = %+v, %v, gauge %v", r, err, reg.Get(IncompleteGauge, nil))
	}
	if versions, _ := published(t, st); len(versions) != 0 {
		t.Fatalf("versions %v", versions)
	}
}
