package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova"
	"github.com/openova-io/openova/products/chargeback/internal/offer"
	"github.com/openova-io/openova/products/chargeback/internal/offerpub"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// committedOfferConfigMap is the commerce-offer ConfigMap holding version 1
// of the default plans book as a previous engine published it, under hash.
// An empty hash is the document's own content_hash.
func committedOfferConfigMap(t *testing.T, hash string) *corev1.ConfigMap {
	t.Helper()
	raw, err := os.ReadFile("../../internal/offerpub/testdata/published-default-offer.json")
	if err != nil {
		t.Fatal(err)
	}
	if hash == "" {
		var head struct {
			ContentHash string `json:"content_hash"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			t.Fatal(err)
		}
		hash = head.ContentHash
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: offerpub.ConfigMapNamespace, Name: offerpub.ConfigMapName, Annotations: map[string]string{
			offerpub.VersionAnnotation: "1", offerpub.HashAnnotation: hash}},
		Data: map[string]string{offerpub.DataKey: string(raw)},
	}
}

// shortReads makes the start's read of the committed offer give up quickly.
func shortReads(t *testing.T) {
	within, every := offerReadWithin, offerReadEvery
	offerReadWithin, offerReadEvery = 200*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { offerReadWithin, offerReadEvery = within, every })
}

// refusedClient is a cluster that refuses every read of the ConfigMap.
func refusedClient() kubernetes.Interface {
	c := k8sfake.NewSimpleClientset()
	c.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, offerpub.ConfigMapName, errors.New("no rights"))
	})
	return c
}

// TestAdoptCommittedOffer: at start an engine without packages adopts the
// offer the cluster holds, only with the adapter on; an engine with packages
// never reads it; with the adapter off nothing is read or recorded and the
// default offer is the engine's; with the adapter on, no ConfigMap, a refused
// read, a document that is not what the ConfigMap commits, or a client that
// cannot be built writes nothing and records the outcome "not imported" with
// its reason: the engine waits for the committed offer and starts.
func TestAdoptCommittedOffer(t *testing.T) {
	ctx := context.Background()
	shortReads(t)
	for _, tc := range []struct {
		name        string
		adapterOn   bool
		packages    bool // the default offer is written before the start
		objects     []runtime.Object
		refused     bool // the cluster refuses the read
		clientErr   error
		wantState   string // the outcome the store records
		wantDetail  string // its detail starts so
		wantClients int
		wantWanted  bool  // OfferImportWanted after the call
		wantVersion int64 // the committed version the store records
	}{
		{name: "adapter off", objects: []runtime.Object{committedOfferConfigMap(t, "")}, wantWanted: true},
		{name: "adopted", adapterOn: true, objects: []runtime.Object{committedOfferConfigMap(t, "")}, wantClients: 1, wantVersion: 1,
			wantState: store.DefaultOfferApplied, wantDetail: "imported the committed offer version 1: "},
		{name: "the cluster holds none", adapterOn: true, wantClients: 1, wantWanted: true,
			wantState: store.DefaultOfferStarted, wantDetail: "not imported: the cluster holds no committed offer"},
		{name: "read refused", adapterOn: true, refused: true, wantClients: 1, wantWanted: true,
			wantState: store.DefaultOfferStarted, wantDetail: "not imported: read "},
		{name: "another hash", adapterOn: true, objects: []runtime.Object{committedOfferConfigMap(t, "sha256:"+strings.Repeat("0", 64))},
			wantState: store.DefaultOfferStarted, wantDetail: "not imported: import: committed offer version 1: the document hashes to", wantClients: 1, wantWanted: true},
		{name: "no client", adapterOn: true, clientErr: errors.New("no token"), wantState: store.DefaultOfferStarted,
			wantDetail: "not imported: build the Kubernetes client: no token", wantClients: 1, wantWanted: true},
		{name: "packages written already", adapterOn: true, packages: true, objects: []runtime.Object{committedOfferConfigMap(t, "")},
			wantState: store.DefaultOfferApplied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testdb.Open(t)
			if tc.packages {
				if _, err := st.EnsureDefaultOffer(ctx, offer.MustDefault(), "test"); err != nil {
					t.Fatal(err)
				}
			}
			clients := 0
			_, err := adoptCommittedOffer(ctx, tc.adapterOn, st, func() (kubernetes.Interface, error) {
				clients++
				if tc.clientErr != nil {
					return nil, tc.clientErr
				}
				if tc.refused {
					return refusedClient(), nil
				}
				return k8sfake.NewSimpleClientset(tc.objects...), nil
			})
			if err != nil {
				t.Fatalf("adoptCommittedOffer: %v", err)
			}
			if state, detail, err := st.DefaultOfferOutcome(ctx); err != nil || state != tc.wantState || !strings.HasPrefix(detail, tc.wantDetail) {
				t.Errorf("the outcome = %q, %q, %v; want %q, %q…", state, detail, err, tc.wantState, tc.wantDetail)
			}
			if clients != tc.wantClients {
				t.Errorf("the Kubernetes client was built %d time(s), want %d", clients, tc.wantClients)
			}
			if wanted, err := st.OfferImportWanted(ctx); err != nil || wanted != tc.wantWanted {
				t.Errorf("OfferImportWanted after the start = %v, %v; want %v", wanted, err, tc.wantWanted)
			}
			version, _, _, err := st.OfferNotCommitted(ctx, 0)
			if err != nil || version != tc.wantVersion {
				t.Errorf("the committed version the store records = %d, %v; want %d", version, err, tc.wantVersion)
			}
			pb, err := st.GetPriceBookByName(ctx, store.PlanBookName)
			if errors.Is(err, store.ErrNotFound) && tc.wantVersion == 0 && !tc.packages {
				return // nothing created the plans book, so it holds no packages
			}
			if err != nil {
				t.Fatal(err)
			}
			settings, err := st.PackageSettingsOf(ctx, pb.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := len(settings) > 0, tc.wantVersion > 0 || tc.packages; got != want {
				t.Errorf("package settings written = %v (%d), want %v", got, len(settings), want)
			}
		})
	}
}

// packageSettings is the number of package settings the plans book holds, 0
// when there is no plans book.
func packageSettings(t *testing.T, st *store.Store) int {
	t.Helper()
	ctx := context.Background()
	pb, err := st.GetPriceBookByName(ctx, store.PlanBookName)
	if errors.Is(err, store.ErrNotFound) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	settings, err := st.PackageSettingsOf(ctx, pb.ID)
	if err != nil {
		t.Fatal(err)
	}
	return len(settings)
}

// planPrices is the number of plan prices the plans book holds, 0 when there
// is no plans book.
func planPrices(t *testing.T, st *store.Store) int {
	t.Helper()
	ctx := context.Background()
	pb, err := st.GetPriceBookByName(ctx, store.PlanBookName)
	if errors.Is(err, store.ErrNotFound) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	items, err := st.ListPriceItems(ctx, pb.ID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, it := range items {
		if strings.HasPrefix(it.SKU, store.PlanSKUPrefix) {
			n++
		}
	}
	return n
}

// TestStartWithoutAReadableOffer: with the adapter on, an engine whose
// import of the committed offer died and that cannot read the offer at the
// next start (the ConfigMap absent, the read refused) starts, serves no
// package and records why; when the ConfigMap appears the watch imports it,
// once.
func TestStartWithoutAReadableOffer(t *testing.T) {
	ctx := context.Background()
	shortReads(t)
	for _, tc := range []struct {
		name   string
		client func() (kubernetes.Interface, error)
		reason string
	}{
		{name: "the ConfigMap absent", client: func() (kubernetes.Interface, error) { return k8sfake.NewSimpleClientset(), nil },
			reason: "not imported: the cluster holds no committed offer"},
		{name: "the read refused", client: func() (kubernetes.Interface, error) { return refusedClient(), nil }, reason: "is forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testdb.Open(t)
			if _, err := st.DB().ExecContext(ctx, `INSERT INTO default_offer (id, state, detail) VALUES (1, 'started', 'import of the committed offer version 1')`); err != nil {
				t.Fatal(err)
			}
			if err := settleOffer(ctx, true, true, st, tc.client); err != nil {
				t.Fatalf("the start without a readable offer stops: %v", err)
			}
			if state, detail, err := st.DefaultOfferOutcome(ctx); err != nil || state != store.DefaultOfferStarted || !strings.Contains(detail, tc.reason) {
				t.Errorf("the outcome = %q, %q, %v; want started, saying %q", state, detail, err, tc.reason)
			}
			if n := packageSettings(t, st); n != 0 {
				t.Errorf("%d package settings written while the committed offer is awaited", n)
			}
			w := &openova.OfferWatch{Repo: st, Import: importWhenWanted(st, true, nil)}
			w.Observe(ctx, committedOfferConfigMap(t, ""))
			w.Observe(ctx, committedOfferConfigMap(t, ""))
			var imports int
			if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE action = 'default_offer.imported'`).Scan(&imports); err != nil || imports != 1 {
				t.Errorf("imports audited = %d, %v; want one", imports, err)
			}
			if state, detail, err := st.DefaultOfferOutcome(ctx); err != nil || state != store.DefaultOfferApplied || !strings.HasPrefix(detail, "imported the committed offer version 1: ") {
				t.Errorf("the outcome after the ConfigMap appeared = %q, %q, %v", state, detail, err)
			}
			if n := packageSettings(t, st); n == 0 {
				t.Error("no package written after the import")
			}
			if err := settleOffer(ctx, true, true, st, tc.client); err != nil {
				t.Fatalf("the next start: %v", err)
			}
		})
	}
}

// TestStartAfterAClientError: a fresh engine whose client cannot be built
// waits for the committed offer; when the cluster answers that it holds none
// it keeps waiting and says so; a start with the adapter off writes the
// default offer.
func TestStartAfterAClientError(t *testing.T) {
	ctx := context.Background()
	st := testdb.Open(t)
	broken := func() (kubernetes.Interface, error) { return nil, errors.New("no token") }
	if err := settleOffer(ctx, true, true, st, broken); err != nil {
		t.Fatalf("the start without a client stops: %v", err)
	}
	if state, detail, err := st.DefaultOfferOutcome(ctx); err != nil || state != store.DefaultOfferStarted || detail != "not imported: build the Kubernetes client: no token" {
		t.Errorf("the outcome = %q, %q, %v", state, detail, err)
	}
	if n := packageSettings(t, st); n != 0 {
		t.Errorf("%d package settings written while the committed offer is awaited", n)
	}
	empty := func() (kubernetes.Interface, error) { return k8sfake.NewSimpleClientset(), nil }
	if err := settleOffer(ctx, true, true, st, empty); err != nil {
		t.Fatalf("the next start: %v", err)
	}
	if state, detail, err := st.DefaultOfferOutcome(ctx); err != nil || state != store.DefaultOfferStarted || detail != "not imported: the cluster holds no committed offer" {
		t.Errorf("the outcome after the cluster answered none = %q, %q, %v; want the engine waiting", state, detail, err)
	}
	if n, p := packageSettings(t, st), planPrices(t, st); n+p != 0 {
		t.Errorf("%d package settings and %d plan prices written while the committed offer is awaited", n, p)
	}
	if err := settleOffer(ctx, true, false, st, broken); err != nil {
		t.Fatalf("the start with the adapter off: %v", err)
	}
	if state, detail, err := st.DefaultOfferOutcome(ctx); err != nil || state != store.DefaultOfferApplied || strings.Contains(detail, "not imported") {
		t.Errorf("the outcome with the adapter off = %q, %q, %v; want the default offer applied", state, detail, err)
	}
	if n := packageSettings(t, st); n == 0 {
		t.Error("the default offer was not written")
	}
}

// TestStartWithTheAdapterOff: with the adapter off no committed offer exists
// by configuration: the engine never reads the cluster, never waits, and
// takes the default offer exactly as before, its plans priced; a wait or a
// died import an earlier start recorded is released.
func TestStartWithTheAdapterOff(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		row  string // the default_offer detail an earlier start left, state started
	}{
		{name: "a fresh engine"},
		{name: "an engine that waited", row: "not imported: the cluster holds no committed offer"},
		{name: "an import that died", row: "import of the committed offer version 1 did not finish; not imported: the cluster holds no committed offer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testdb.Open(t)
			if tc.row != "" {
				if _, err := st.DB().ExecContext(ctx, `INSERT INTO default_offer (id, state, detail) VALUES (1, 'started', $1)`, tc.row); err != nil {
					t.Fatal(err)
				}
			}
			never := func() (kubernetes.Interface, error) {
				t.Error("the cluster was read with the adapter off")
				return nil, errors.New("the adapter is off")
			}
			if err := settleOffer(ctx, true, false, st, never); err != nil {
				t.Fatalf("the start: %v", err)
			}
			if state, detail, err := st.DefaultOfferOutcome(ctx); err != nil || state != store.DefaultOfferApplied || strings.Contains(detail, "not imported") {
				t.Errorf("the outcome = %q, %q, %v; want the default offer applied", state, detail, err)
			}
			if n, p := packageSettings(t, st), planPrices(t, st); n == 0 || p == 0 {
				t.Errorf("%d package settings and %d plan prices; want the default offer's", n, p)
			}
		})
	}
}

// TestStartStopsOnADatabaseError: a read of the committed offer that fails
// is recorded and the engine waits; only a database error stops the start.
func TestStartStopsOnADatabaseError(t *testing.T) {
	ctx := context.Background()
	testdb.Open(t) // the schema, wiped
	shortReads(t)
	db, err := store.Open(ctx, os.Getenv(testdb.EnvVar))
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(db)
	closing := func() (kubernetes.Interface, error) {
		_ = db.Close()
		return refusedClient(), nil
	}
	if err := settleOffer(ctx, false, true, st, closing); err == nil {
		t.Fatal("the start went on without the database that records the wait")
	}
}
