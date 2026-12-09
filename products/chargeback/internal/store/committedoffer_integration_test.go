package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/offer"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// committedWithoutS is a committed offer of version 3 that no longer sells
// plan.s and prices plan.m at 59.88 a year (stated, so it wins over the
// book's 53.88) and plan.l at 99 a year (not stated, so the book's price
// stays).
func committedWithoutS(t *testing.T) store.CommittedOffer {
	t.Helper()
	o := offer.MustDefault()
	var items []offer.PriceItem
	for _, it := range o.PriceItems {
		switch it.SKU {
		case "plan.s":
			continue
		case "plan.m":
			it.AnnualPrice = "59.88"
		case "plan.l":
			it.AnnualPrice = "99"
		}
		items = append(items, it)
	}
	o.PriceItems = items
	var pkgs []offer.Package
	for _, p := range o.Document.Packages {
		if p.SKU != "plan.s" {
			pkgs = append(pkgs, p)
		}
	}
	o.Document.Packages = pkgs
	return store.CommittedOffer{
		Version:  3,
		Hash:     "sha256:" + strings.Repeat("3", 64),
		Document: json.RawMessage(`{"version":3}`),
		Offer:    o,
		Stated:   map[string]bool{"plan.m": true},
	}
}

func adopt(t *testing.T, st *store.Store, c store.CommittedOffer) store.DefaultOfferResult {
	t.Helper()
	res, err := st.AdoptCommittedOffer(context.Background(), c, "test")
	if err != nil {
		t.Fatalf("AdoptCommittedOffer: %v", err)
	}
	return res
}

func importWanted(t *testing.T, st *store.Store) bool {
	t.Helper()
	w, err := st.OfferImportWanted(context.Background())
	if err != nil {
		t.Fatalf("OfferImportWanted: %v", err)
	}
	return w
}

// planAnnuals is the plans book's plan items: sku → annual price without
// trailing zeros.
func planAnnuals(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	ctx := context.Background()
	pb, err := st.GetPriceBookByName(ctx, store.PlanBookName)
	if err != nil {
		t.Fatal(err)
	}
	items, err := st.ListPriceItems(ctx, pb.ID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, it := range items {
		if strings.HasPrefix(it.SKU, store.PlanSKUPrefix) && it.AnnualPrice != nil {
			out[it.SKU] = strings.TrimRight(strings.TrimRight(string(*it.AnnualPrice), "0"), ".")
		}
	}
	return out
}

// customerOn writes a customer on the plan of that slug.
func customerOn(t *testing.T, st *store.Store, plan string) {
	t.Helper()
	if _, err := st.CreateCustomer(context.Background(), store.CustomerInput{Slug: "on-" + plan, Name: "On " + plan, AdminEmail: "ops@" + plan + ".example", PlanSlug: plan}); err != nil {
		t.Fatal(err)
	}
}

// TestIntegrationCommittedOfferAdoptedOnce: a fresh engine adopts the
// committed offer — its packages, its stated prices, without the plan it no
// longer sells and no customer is on — records its version as the newest and
// committed, and does it once: a second import and the default offer write
// nothing after it.
func TestIntegrationCommittedOfferAdoptedOnce(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	if !importWanted(t, st) {
		t.Fatal("a fresh engine does not want the committed offer")
	}
	customerOn(t, st, "m")
	c := committedWithoutS(t)
	res := adopt(t, st, c)
	if res.State != store.DefaultOfferApplied || !res.Wrote {
		t.Fatalf("import = %+v, want applied and written", res)
	}
	for _, want := range []string{"imported the committed offer version 3: ", "1 re-priced", "3 package setting(s)", "1 plan item(s) the offer does not sell removed"} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("detail %q lacks %q", res.Detail, want)
		}
	}
	if strings.Contains(res.Detail, "kept") {
		t.Errorf("detail %q keeps a plan no customer is on", res.Detail)
	}
	plans := planAnnuals(t, st)
	if _, ok := plans["plan.s"]; ok {
		t.Errorf("plan.s is still in the book: %v", plans)
	}
	if plans["plan.m"] != "59.88" || plans["plan.l"] != "95.88" || plans["plan.xl"] != "167.88" {
		t.Errorf("plans = %v; plan.m the stated 59.88, plan.l and plan.xl the book's", plans)
	}
	if items, features, cells, settings := countOffer(t, st); items != 11 || features != 27 || cells != 57 || settings != 3 {
		t.Errorf("written: %d items, %d features, %d cells, %d settings", items, features, cells, settings)
	}
	if importWanted(t, st) {
		t.Error("an engine that imported still wants the committed offer")
	}
	tx, version, hash, err := st.BeginOffer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	if version != 3 || hash != c.Hash {
		t.Errorf("newest version = %d %s, want 3 %s", version, hash, c.Hash)
	}
	if v, _, open, err := st.OfferNotCommitted(ctx, 0); err != nil || v != 3 || open {
		t.Errorf("OfferNotCommitted = %d %v %v; the imported version is committed", v, open, err)
	}
	before := offerSnapshot(t, st)
	if again := adopt(t, st, c); again.Wrote || again.State != store.DefaultOfferApplied {
		t.Errorf("a second import = %+v, want nothing written", again)
	}
	if res := ensureOffer(t, st, offer.MustDefault()); res.Wrote || res.State != store.DefaultOfferApplied {
		t.Errorf("the default offer after an import = %+v, want nothing written", res)
	}
	if after := offerSnapshot(t, st); after != before {
		t.Error("a second import or the default offer wrote over the imported packages")
	}
}

// TestIntegrationCommittedOfferKeepsAPlanACustomerIsOn: a plan the committed
// offer no longer sells stays in the book while a customer is on it.
func TestIntegrationCommittedOfferKeepsAPlanACustomerIsOn(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	if _, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "ops@acme.example", PlanSlug: "s"}); err != nil {
		t.Fatal(err)
	}
	res := adopt(t, st, committedWithoutS(t))
	if !res.Wrote || !strings.Contains(res.Detail, "0 plan item(s) the offer does not sell removed, 1 kept because a customer is on it (plan.s)") {
		t.Fatalf("import = %+v", res)
	}
	if plans := planAnnuals(t, st); plans["plan.s"] != "29.88" {
		t.Errorf("plans = %v; plan.s stays while a customer is on it", plans)
	}
}

// TestIntegrationCommittedOfferNeverOverPackages: an engine whose packages
// are written — by the default offer or by hand — or that published the
// committed version itself imports nothing.
func TestIntegrationCommittedOfferNeverOverPackages(t *testing.T) {
	ctx := context.Background()
	t.Run("the default offer was written", func(t *testing.T) {
		st := testdb.Open(t)
		ensureOffer(t, st, offer.MustDefault())
		if importWanted(t, st) {
			t.Error("an engine with the default offer wants the committed offer")
		}
		before := offerSnapshot(t, st)
		if res := adopt(t, st, committedWithoutS(t)); res.Wrote || res.State != store.DefaultOfferApplied {
			t.Errorf("import = %+v, want nothing written", res)
		}
		if offerSnapshot(t, st) != before {
			t.Error("the import wrote over the default offer")
		}
	})
	t.Run("a package has settings", func(t *testing.T) {
		st := testdb.Open(t)
		pb, _, err := st.EnsurePlanBook(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutPackageSettings(ctx, pb.ID, "plan.m", store.PackageSettingsInput{Tagline: "By hand"}); err != nil {
			t.Fatal(err)
		}
		if importWanted(t, st) {
			t.Error("an engine with package settings wants the committed offer")
		}
		res := adopt(t, st, committedWithoutS(t))
		if res.Wrote || res.Detail != "1 package setting(s) are written already" {
			t.Errorf("import = %+v", res)
		}
		if plans := planAnnuals(t, st); plans["plan.s"] != "29.88" || plans["plan.m"] != "53.88" {
			t.Errorf("plans = %v, want the book untouched", plans)
		}
	})
	t.Run("this engine published the version already", func(t *testing.T) {
		st := testdb.Open(t)
		publish(t, st, 3, "sha256:own")
		res := adopt(t, st, committedWithoutS(t))
		if res.Wrote || res.Detail != "this engine published version 3 already; the cluster holds version 3" {
			t.Errorf("import = %+v", res)
		}
		if _, err := st.GetPriceBookByName(ctx, store.PlanBookName); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("the plans book: %v, want none written", err)
		}
	})
}

// TestIntegrationCommittedOfferFinishesAnImportThatDied: an import that died
// mid-way is wanted again and finished by the next import, never by the
// default offer; a default offer that died mid-way is never finished by an
// import.
func TestIntegrationCommittedOfferFinishesAnImportThatDied(t *testing.T) {
	ctx := context.Background()
	t.Run("an import died", func(t *testing.T) {
		st := testdb.Open(t)
		if err := st.SetDefaultOfferDetailForTest(ctx, store.DefaultOfferStarted, "import of the committed offer version 3"); err != nil {
			t.Fatal(err)
		}
		if !importWanted(t, st) {
			t.Error("an import that died is not wanted again")
		}
		res, err := st.EnsureDefaultOffer(ctx, offer.MustDefault(), "test")
		if !errors.Is(err, store.ErrOfferImportPending) || !strings.Contains(err.Error(), "import of the committed offer version 3") || res.Wrote {
			t.Fatalf("the default offer over an import that died = %+v, %v", res, err)
		}
		if _, err := st.GetPriceBookByName(ctx, store.PlanBookName); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("the default offer wrote the book over an import that died: %v", err)
		}
		if res := adopt(t, st, committedWithoutS(t)); res.State != store.DefaultOfferApplied || !res.Wrote {
			t.Fatalf("the next import = %+v, want applied", res)
		}
		if importWanted(t, st) {
			t.Error("a finished import is still wanted")
		}
	})
	t.Run("the default offer died", func(t *testing.T) {
		st := testdb.Open(t)
		if err := st.SetDefaultOfferStateForTest(ctx, store.DefaultOfferStarted); err != nil {
			t.Fatal(err)
		}
		if importWanted(t, st) {
			t.Error("a default offer that died wants the committed offer")
		}
		if res := adopt(t, st, committedWithoutS(t)); res.Wrote || res.State != store.DefaultOfferStarted {
			t.Errorf("import = %+v, want nothing written", res)
		}
	})
}

// TestIntegrationCommittedOfferTwoReplicasImportOnce: two replicas of an
// empty engine import the same committed offer at once: the lock makes one
// write and the other read its decision; neither fails.
func TestIntegrationCommittedOfferTwoReplicasImportOnce(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	customerOn(t, st, "m")
	c := committedWithoutS(t)
	var (
		wg      sync.WaitGroup
		results [2]store.DefaultOfferResult
		errs    [2]error
	)
	start := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = st.AdoptCommittedOffer(ctx, c, "test")
		}(i)
	}
	close(start)
	wg.Wait()
	wrote := 0
	for i, res := range results {
		if errs[i] != nil {
			t.Errorf("replica %d: %v", i, errs[i])
		}
		if res.Wrote {
			wrote++
		}
	}
	if wrote != 1 {
		t.Errorf("%d replicas wrote (%+v), want exactly one", wrote, results)
	}
	if items, features, cells, settings := countOffer(t, st); items != 11 || features != 27 || cells != 57 || settings != 3 {
		t.Errorf("written: %d items, %d features, %d cells, %d settings", items, features, cells, settings)
	}
	var imports int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE action = 'default_offer.imported'`).Scan(&imports); err != nil || imports != 1 {
		t.Errorf("imports audited = %d, %v; want one", imports, err)
	}
	if importWanted(t, st) {
		t.Error("an engine that imported still wants the committed offer")
	}
}

// TestIntegrationCommittedOfferRestartAfterWritesLanded: the process stops
// after the import's writes landed and before the decision says applied: the
// next start finishes the import with the same data, and the default offer
// writes nothing after it.
func TestIntegrationCommittedOfferRestartAfterWritesLanded(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	customerOn(t, st, "m")
	c := committedWithoutS(t)
	adopt(t, st, c)
	plans := planAnnuals(t, st)
	if err := st.SetDefaultOfferDetailForTest(ctx, store.DefaultOfferStarted, "import of the committed offer version 3"); err != nil {
		t.Fatal(err)
	}
	if !importWanted(t, st) {
		t.Fatal("an import whose writes landed and that did not finish is not wanted again")
	}
	res := adopt(t, st, c)
	if res.State != store.DefaultOfferApplied || !res.Wrote || !strings.Contains(res.Detail, "imported the committed offer version 3: ") {
		t.Fatalf("the import after the restart = %+v, want applied", res)
	}
	if got := planAnnuals(t, st); !reflect.DeepEqual(got, plans) {
		t.Errorf("plans after the restart = %v, want %v", got, plans)
	}
	if items, features, cells, settings := countOffer(t, st); items != 11 || features != 27 || cells != 57 || settings != 3 {
		t.Errorf("written: %d items, %d features, %d cells, %d settings", items, features, cells, settings)
	}
	if importWanted(t, st) {
		t.Error("a finished import is still wanted")
	}
	if res := ensureOffer(t, st, offer.MustDefault()); res.Wrote || res.State != store.DefaultOfferApplied {
		t.Errorf("the default offer after the restart = %+v, want nothing written", res)
	}
}

// TestIntegrationCommittedOfferNoCustomerRemovesNothing: an engine that holds
// no customer yet (a rebuilt database before the Organization sync) cannot
// know whether one is on a plan the offer does not sell: it removes nothing
// and says so.
func TestIntegrationCommittedOfferNoCustomerRemovesNothing(t *testing.T) {
	st := testdb.Open(t)
	res := adopt(t, st, committedWithoutS(t))
	if !res.Wrote || !strings.Contains(res.Detail, "no plan item removed: the engine holds no customer yet, so whether one is on plan.s cannot be known") {
		t.Fatalf("import = %+v", res)
	}
	if plans := planAnnuals(t, st); plans["plan.s"] != "29.88" {
		t.Errorf("plans = %v; plan.s stays while no customer can be seen", plans)
	}
}

// TestIntegrationCommittedOfferAllOrNothing: the removal of the unsold plan
// and the committed version are one transaction: a version that cannot be
// written leaves the plan in the book and the import wanted; the next import
// lands both.
func TestIntegrationCommittedOfferAllOrNothing(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	customerOn(t, st, "m")
	broken := committedWithoutS(t)
	broken.Document = json.RawMessage(`{"version":3`)
	if res, err := st.AdoptCommittedOffer(ctx, broken, "test"); err == nil {
		t.Fatalf("an import whose version cannot be written = %+v, want an error", res)
	}
	if plans := planAnnuals(t, st); plans["plan.s"] != "29.88" {
		t.Errorf("plans = %v; the removal landed without the version", plans)
	}
	tx, newest, _, err := st.BeginOffer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	if newest != 0 {
		t.Errorf("newest version = %d, want none written", newest)
	}
	if !importWanted(t, st) {
		t.Fatal("a failed import is not wanted again")
	}
	if res := adopt(t, st, committedWithoutS(t)); res.State != store.DefaultOfferApplied || !strings.Contains(res.Detail, "1 plan item(s) the offer does not sell removed") {
		t.Fatalf("the next import = %+v", res)
	}
	if _, ok := planAnnuals(t, st)["plan.s"]; ok {
		t.Error("plan.s is still in the book after the import")
	}
}

// TestIntegrationCommittedOfferRefusesAnEmptyOne: a committed offer without a
// version, a hash or its document is refused before anything is written.
func TestIntegrationCommittedOfferRefusesAnEmptyOne(t *testing.T) {
	st := testdb.Open(t)
	for name, edit := range map[string]func(*store.CommittedOffer){
		"no version":  func(c *store.CommittedOffer) { c.Version = 0 },
		"no hash":     func(c *store.CommittedOffer) { c.Hash = "" },
		"no document": func(c *store.CommittedOffer) { c.Document = nil },
	} {
		c := committedWithoutS(t)
		edit(&c)
		if _, err := st.AdoptCommittedOffer(context.Background(), c, "test"); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if !importWanted(t, st) {
		t.Error("a refused import recorded a decision")
	}
}

// publish writes one published version, as the publisher does.
func publish(t *testing.T, st *store.Store, version int64, hash string) {
	t.Helper()
	ctx := context.Background()
	tx, _, _, err := st.BeginOffer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := store.InsertOfferVersion(ctx, tx, version, hash, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// TestIntegrationOfferCommittedMarksTheVersionTheClusterHolds: the cluster's
// version and hash mark that row committed, once; the newest version stays
// open until then, and only once it is older than the age asked about.
func TestIntegrationOfferCommittedMarksTheVersionTheClusterHolds(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	if v, _, open, err := st.OfferNotCommitted(ctx, 0); err != nil || v != 0 || open {
		t.Fatalf("nothing published: OfferNotCommitted = %d %v %v", v, open, err)
	}
	publish(t, st, 1, "sha256:one")
	publish(t, st, 2, "sha256:two")
	if _, _, open, err := st.OfferNotCommitted(ctx, time.Hour); err != nil || open {
		t.Errorf("a version published just now is open after an hour: %v %v", open, err)
	}
	if v, at, open, err := st.OfferNotCommitted(ctx, 0); err != nil || v != 2 || !open || at.IsZero() {
		t.Errorf("OfferNotCommitted = %d %v %v %v, want version 2 open", v, at, open, err)
	}
	for _, m := range []struct {
		version int64
		hash    string
	}{{2, "sha256:one"}, {3, "sha256:two"}} {
		if marked, err := st.MarkOfferCommitted(ctx, m.version, m.hash); err != nil || marked {
			t.Errorf("MarkOfferCommitted(%d, %s) = %v %v, want nothing marked", m.version, m.hash, marked, err)
		}
	}
	// The cluster received version 1 only (version 2 was superseded on the
	// way): the newest stays open.
	if marked, err := st.MarkOfferCommitted(ctx, 1, "sha256:one"); err != nil || !marked {
		t.Errorf("MarkOfferCommitted(1) = %v %v, want marked", marked, err)
	}
	if v, _, open, _ := st.OfferNotCommitted(ctx, 0); v != 2 || !open {
		t.Errorf("version 1 committed: OfferNotCommitted = %d %v, want version 2 open", v, open)
	}
	if marked, err := st.MarkOfferCommitted(ctx, 2, "sha256:two"); err != nil || !marked {
		t.Errorf("MarkOfferCommitted(2) = %v %v, want marked", marked, err)
	}
	if marked, err := st.MarkOfferCommitted(ctx, 2, "sha256:two"); err != nil || marked {
		t.Errorf("a second MarkOfferCommitted(2) = %v %v, want nothing marked", marked, err)
	}
	if v, _, open, err := st.OfferNotCommitted(ctx, 0); err != nil || v != 2 || open {
		t.Errorf("version 2 committed: OfferNotCommitted = %d %v %v", v, open, err)
	}
}
