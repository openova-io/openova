package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova"
	"github.com/openova-io/openova/products/chargeback/internal/offer"
	"github.com/openova-io/openova/products/chargeback/internal/offerpub"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// The tests of this file run an engine whose cluster holds version 0 of the
// committed offer: the document catalyst-api commits to a Sovereign that has
// none. Only this engine's first publication makes it version 1, so the
// engine must not wait for a published one.

// waitsForOffer is the decision row of an engine that found no committed
// offer and waits for one.
const waitsForOffer = "not imported: the cluster holds no committed offer"

// unpublishedConfigMap is the committed offer at version 0.
func unpublishedConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: offerpub.ConfigMapNamespace, Name: offerpub.ConfigMapName,
			Annotations: map[string]string{offerpub.VersionAnnotation: "0", offerpub.HashAnnotation: "sha256:00"},
		},
		Data: map[string]string{offerpub.DataKey: `{"version":0}`},
	}
}

// settleWith runs the start's settleOffer in a cluster that holds cm, or no
// ConfigMap at all when cm is nil.
func settleWith(t *testing.T, st *store.Store, defaultOn bool, cm *corev1.ConfigMap) {
	t.Helper()
	shortReads(t)
	client := func() (kubernetes.Interface, error) {
		if cm == nil {
			return k8sfake.NewSimpleClientset(), nil
		}
		return k8sfake.NewSimpleClientset(cm), nil
	}
	if err := settleOffer(context.Background(), defaultOn, true, st, client); err != nil {
		t.Fatalf("settleOffer: %v", err)
	}
}

func offerPublisher(st *store.Store) *offerpub.Publisher {
	return &offerpub.Publisher{Store: st, Seller: "sovereign.example"}
}

// observeUnpublished is the watch seeing version 0 once.
func observeUnpublished(st *store.Store, defaultOn bool) {
	w := &openova.OfferWatch{Repo: st, Import: importWhenWanted(st, defaultOn, offerPublisher(st))}
	w.Observe(context.Background(), unpublishedConfigMap())
}

func offerVersions(t *testing.T, st *store.Store) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRowContext(context.Background(), `SELECT count(*) FROM offer_versions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func offerDecision(t *testing.T, st *store.Store) (state, detail string) {
	t.Helper()
	state, detail, err := st.DefaultOfferOutcome(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return state, detail
}

func execSQL(t *testing.T, st *store.Store, query string, args ...any) {
	t.Helper()
	if _, err := st.DB().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func smallPlanPrice(t *testing.T, st *store.Store) string {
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
	for _, it := range items {
		if it.SKU == "plan.s" {
			return string(it.UnitPrice)
		}
	}
	t.Fatal("the plans book holds no plan.s")
	return ""
}

// setSmallPlanPrice sets plan.s by hand and returns the price as stored.
func setSmallPlanPrice(t *testing.T, st *store.Store) string {
	t.Helper()
	ctx := context.Background()
	pb, err := st.GetPriceBookByName(ctx, store.PlanBookName)
	if err != nil {
		t.Fatal(err)
	}
	price := store.Decimal("0.00341233")
	if _, err := st.UpdatePriceItem(ctx, pb.ID, "plan.s", store.PriceItemPatch{UnitPrice: &price}); err != nil {
		t.Fatal(err)
	}
	return smallPlanPrice(t, st)
}

// fullOffer writes a complete offer, as a sovereign-admin who filled the plans
// book has it.
func fullOffer(t *testing.T, st *store.Store) {
	t.Helper()
	if _, err := st.EnsureDefaultOffer(context.Background(), offer.MustDefault(), "test"); err != nil {
		t.Fatal(err)
	}
}

// TestUnpublishedOffer_FreshInstallPublishesVersion1: a fresh engine that
// reads version 0 at its start has a plans book and publishes version 1; a
// restart, still at version 0, keeps a price set by hand since.
func TestUnpublishedOffer_FreshInstallPublishesVersion1(t *testing.T) {
	st := testdb.Open(t)
	settleWith(t, st, true, unpublishedConfigMap())
	r, err := offerPublisher(st).PublishIfChanged(context.Background())
	if err != nil || r.Version != 1 {
		t.Fatalf("fresh install: published %+v, %v; want version 1", r, err)
	}
	want := setSmallPlanPrice(t, st)
	settleWith(t, st, true, unpublishedConfigMap())
	observeUnpublished(st, true)
	if got := smallPlanPrice(t, st); got != want {
		t.Errorf("after a restart plan.s = %s, want the hand-set %s", got, want)
	}
}

// TestUnpublishedOffer_SeenByTheWatch: the engine starts before the ConfigMap
// exists and publishes nothing; the watch then sees version 0 and publishes
// one version, once.
func TestUnpublishedOffer_SeenByTheWatch(t *testing.T) {
	st := testdb.Open(t)
	settleWith(t, st, true, nil)
	if r, err := offerPublisher(st).PublishIfChanged(context.Background()); err != nil || offerVersions(t, st) != 0 {
		t.Fatalf("while it waits: published %+v, %v; want nothing", r, err)
	}
	observeUnpublished(st, true)
	observeUnpublished(st, true)
	state, detail := offerDecision(t, st)
	if n := offerVersions(t, st); n != 1 || state != store.DefaultOfferApplied {
		t.Errorf("after version 0: %d versions, %s %q; want 1 and applied", n, state, detail)
	}
}

// TestUnpublishedOffer_UpgradeKeepsAHandSetOffer: a complete offer set by hand
// is kept and published, with no decision row and with one that waits.
func TestUnpublishedOffer_UpgradeKeepsAHandSetOffer(t *testing.T) {
	for name, row := range map[string]string{"no decision row": "", "a row that waits": waitsForOffer} {
		t.Run(name, func(t *testing.T) {
			st := testdb.Open(t)
			fullOffer(t, st)
			want := setSmallPlanPrice(t, st)
			execSQL(t, st, `DELETE FROM default_offer`)
			if row != "" {
				execSQL(t, st, `INSERT INTO default_offer (id, state, detail) VALUES (1, 'started', $1)`, row)
			}
			settleWith(t, st, true, unpublishedConfigMap())
			state, detail := offerDecision(t, st)
			if got := smallPlanPrice(t, st); state != store.DefaultOfferSkipped || got != want {
				t.Errorf("%s %q, plan.s = %s; want skipped and %s", state, detail, got, want)
			}
			if r, err := offerPublisher(st).PublishIfChanged(context.Background()); err != nil || r.Version != 1 {
				t.Errorf("published %+v, %v; want the hand-set offer as version 1", r, err)
			}
		})
	}
}

// TestUnpublishedOffer_UpgradeKeepsHandSetPrices: a plans book with a price
// set by hand and no package setting keeps the price.
func TestUnpublishedOffer_UpgradeKeepsHandSetPrices(t *testing.T) {
	st := testdb.Open(t)
	if _, _, err := st.EnsurePlanBook(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := setSmallPlanPrice(t, st)
	execSQL(t, st, `INSERT INTO default_offer (id, state, detail) VALUES (1, 'started', $1)`, waitsForOffer)
	settleWith(t, st, true, unpublishedConfigMap())
	if got := smallPlanPrice(t, st); got != want {
		state, detail := offerDecision(t, st)
		t.Errorf("%s %q: plan.s = %s, want the hand-set %s", state, detail, got, want)
	}
	if packageSettings(t, st) == 0 {
		t.Error("the default offer's package settings are missing")
	}
}

// TestUnpublishedOffer_NeverReplacesAPublishedOne: an engine with a new
// database imports the published offer the cluster holds, never the default,
// and an import of a published version that has started is not released by
// version 0.
func TestUnpublishedOffer_NeverReplacesAPublishedOne(t *testing.T) {
	st := testdb.Open(t)
	settleWith(t, st, true, committedOfferConfigMap(t, ""))
	if state, detail := offerDecision(t, st); state != store.DefaultOfferApplied || !strings.HasPrefix(detail, "imported") {
		t.Errorf("new database: %s %q, want applied and imported", state, detail)
	}

	st = testdb.Open(t)
	execSQL(t, st, `INSERT INTO default_offer (id, state, detail) VALUES (1, 'started', 'import of the committed offer version 1')`)
	settleWith(t, st, true, unpublishedConfigMap())
	observeUnpublished(st, true)
	if state, detail := offerDecision(t, st); state != store.DefaultOfferStarted || packageSettings(t, st) != 0 {
		t.Errorf("a started import was released: %s %q", state, detail)
	}
}

// TestUnpublishedOffer_StartsTogether: engines that start at once on one
// database write the default offer once and publish one version.
func TestUnpublishedOffer_StartsTogether(t *testing.T) {
	ctx := context.Background()
	st := testdb.Open(t)
	shortReads(t)
	client := func() (kubernetes.Interface, error) { return k8sfake.NewSimpleClientset(unpublishedConfigMap()), nil }
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := settleOffer(ctx, true, true, st, client); err != nil {
				t.Errorf("settleOffer: %v", err)
			}
			observeUnpublished(st, true)
		}()
	}
	wg.Wait()
	var writes int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE action = 'default_offer.applied'`).Scan(&writes); err != nil {
		t.Fatal(err)
	}
	if n := offerVersions(t, st); writes != 1 || n != 1 {
		t.Errorf("%d writes and %d versions, want 1 and 1", writes, n)
	}
}

// TestUnpublishedOffer_HandSetDuringTheWaitIsPublished: an offer set by hand
// while the engine waited is published by the observation of version 0, with
// the default offer on and off.
func TestUnpublishedOffer_HandSetDuringTheWaitIsPublished(t *testing.T) {
	for name, defaultOn := range map[string]bool{"default offer on": true, "default offer off": false} {
		t.Run(name, func(t *testing.T) {
			st := testdb.Open(t)
			fullOffer(t, st)
			want := setSmallPlanPrice(t, st)
			execSQL(t, st, `UPDATE default_offer SET state = 'started', detail = $1`, waitsForOffer)
			observeUnpublished(st, defaultOn)
			if n := offerVersions(t, st); n != 1 {
				state, detail := offerDecision(t, st)
				t.Errorf("%s %q: %d versions, want 1", state, detail, n)
			}
			if got := smallPlanPrice(t, st); got != want {
				t.Errorf("plan.s = %s, want the hand-set %s", got, want)
			}
		})
	}
}

// TestUnpublishedOffer_DiedWriteIsFinishedWithTheDefaultOff: a default write
// that died is finished by a start with the default offer off, so the offer is
// whole and published.
func TestUnpublishedOffer_DiedWriteIsFinishedWithTheDefaultOff(t *testing.T) {
	st := testdb.Open(t)
	fullOffer(t, st)
	execSQL(t, st, `UPDATE default_offer SET state = 'started', detail = ''`)
	settleWith(t, st, false, unpublishedConfigMap())
	observeUnpublished(st, false)
	if n := offerVersions(t, st); n != 1 {
		state, detail := offerDecision(t, st)
		t.Errorf("%s %q: %d versions, want 1", state, detail, n)
	}
}
