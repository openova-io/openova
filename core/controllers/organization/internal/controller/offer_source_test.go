// Tests of the committed offer (BSS-103): the rows of the states and events
// table in docs/ledger/plan/found/BSS-103.md, one test per row.
package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

// staticOffer is an OfferSource with one answer.
type staticOffer struct {
	doc *offer.Document
	err error
}

func (s staticOffer) Current() (*offer.Document, error) { return s.doc, s.err }

// fakeOfferStore is an offerStore with one answer for the key of the
// committed offer; any other key is a test failure.
type fakeOfferStore struct {
	t      *testing.T
	synced bool
	item   interface{}
	exists bool
	err    error
}

func (s *fakeOfferStore) HasSynced() bool { return s.synced }

func (s *fakeOfferStore) GetByKey(key string) (interface{}, bool, error) {
	if key != "catalyst-system/commerce-offer" {
		s.t.Errorf("read the store by key %q, want catalyst-system/commerce-offer", key)
	}
	return s.item, s.exists, s.err
}

// publishedOfferBody is the default offer with the shape of plan.m set to
// vcpu and memoryGB and the cheapest package moved to cheapest (empty: kept),
// hashed again as the BSS publish step commits it.
func publishedOfferBody(t *testing.T, vcpu, memoryGB, cheapest string, rename ...string) []byte {
	t.Helper()
	var doc map[string]any
	raw := offer.Default().Raw
	for i := 0; i+1 < len(rename); i += 2 { // rename: sku, new sku, ...; every reference to the sku follows it
		raw = bytes.ReplaceAll(raw, []byte(`"`+rename[i]+`"`), []byte(`"`+rename[i+1]+`"`))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	for _, p := range doc["packages"].([]any) {
		m := p.(map[string]any)
		if m["sku"] == "plan.m" {
			m["shape"] = map[string]any{"vcpu": vcpu, "memory_gb": memoryGB, "disk_gb": "60"}
		}
		if m["sku"] == cheapest {
			m["price_month"] = "0.990"
		}
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if doc["content_hash"], err = offer.Hash(b); err != nil {
		t.Fatal(err)
	}
	if b, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if _, err := offer.Parse(b); err != nil {
		t.Fatalf("the published variant does not parse: %v", err)
	}
	return b
}

func offerConfigMap(uid, rv string, body []byte) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst-system", Name: "commerce-offer", UID: types.UID(uid), ResourceVersion: rv},
		Data:       map[string]string{"offer.json": string(body)},
	}
}

// mVCPU is the vcpu of plan.m in doc, "" when doc has no plan.m.
func mVCPU(doc *offer.Document) string {
	if doc == nil {
		return ""
	}
	p, _ := doc.PackageBySlug("m")
	return p.VCPU
}

func TestCommittedOffer(t *testing.T) {
	valid := publishedOfferBody(t, "4", "8", "")
	invalid := bytes.Replace(valid, []byte(`"4"`), []byte(`"5"`), 1) // the content hash no longer holds
	if _, err := offer.Parse(invalid); err == nil {
		t.Fatal("the invalid fixture parses")
	}
	defaultM := mVCPU(offer.Default())
	if defaultM == "4" || defaultM == "" {
		t.Fatalf("the default plan.m vcpu is %q; the fixture must differ from it", defaultM)
	}

	t.Run("1_not_synced", func(t *testing.T) {
		c := &committedOffer{store: &fakeOfferStore{t: t, item: offerConfigMap("u", "1", valid), exists: true}}
		doc, err := c.Current()
		if err == nil || doc != nil || !strings.Contains(err.Error(), "not synced") {
			t.Fatalf("not synced = (%v, %v), want no document and a not-synced error", doc, err)
		}
	})
	t.Run("2_absent", func(t *testing.T) {
		c := &committedOffer{store: &fakeOfferStore{t: t, synced: true}}
		doc, err := c.Current()
		if err != nil || doc == nil || doc.ContentHash != offer.Default().ContentHash {
			t.Fatalf("absent = (%v, %v), want the default offer", doc, err)
		}
	})
	t.Run("3_store_error", func(t *testing.T) {
		c := &committedOffer{store: &fakeOfferStore{t: t, synced: true, err: errors.New("store down")}}
		doc, err := c.Current()
		if err == nil || doc != nil || !strings.Contains(err.Error(), "store down") {
			t.Fatalf("store error = (%v, %v), want no document and the store's error", doc, err)
		}
	})
	t.Run("4_valid", func(t *testing.T) {
		c := &committedOffer{store: &fakeOfferStore{t: t, synced: true, exists: true, item: offerConfigMap("u", "1", valid)}}
		doc, err := c.Current()
		if err != nil || mVCPU(doc) != "4" {
			t.Fatalf("valid = (m vcpu %q, %v), want the published m vcpu 4", mVCPU(doc), err)
		}
	})
	t.Run("5_valid_then_invalid", func(t *testing.T) {
		s := &fakeOfferStore{t: t, synced: true, exists: true, item: offerConfigMap("u", "1", valid)}
		c := &committedOffer{store: s}
		if doc, err := c.Current(); err != nil || mVCPU(doc) != "4" {
			t.Fatalf("valid first = (%q, %v)", mVCPU(doc), err)
		}
		s.item = offerConfigMap("u", "2", invalid)
		doc, err := c.Current()
		if err == nil || doc != nil || !strings.Contains(err.Error(), "resourceVersion 2") {
			t.Fatalf("invalid after valid = (%v, %v), want no document (never the one before) and an error naming the version", doc, err)
		}
	})
	t.Run("6_invalid_then_valid", func(t *testing.T) {
		s := &fakeOfferStore{t: t, synced: true, exists: true, item: offerConfigMap("u", "1", invalid)}
		c := &committedOffer{store: s}
		if doc, err := c.Current(); err == nil || doc != nil {
			t.Fatalf("invalid first = (%v, %v), want an error", doc, err)
		}
		s.item = offerConfigMap("u", "2", valid)
		if doc, err := c.Current(); err != nil || mVCPU(doc) != "4" {
			t.Fatalf("valid after invalid = (%q, %v), want the published m vcpu 4", mVCPU(doc), err)
		}
	})
	t.Run("7_deleted", func(t *testing.T) {
		s := &fakeOfferStore{t: t, synced: true, exists: true, item: offerConfigMap("u", "1", valid)}
		c := &committedOffer{store: s}
		if doc, err := c.Current(); err != nil || mVCPU(doc) != "4" {
			t.Fatalf("valid first = (%q, %v)", mVCPU(doc), err)
		}
		s.item, s.exists = nil, false
		if doc, err := c.Current(); err != nil || mVCPU(doc) != defaultM {
			t.Fatalf("deleted = (%q, %v), want the default m vcpu %q", mVCPU(doc), err, defaultM)
		}
	})
	t.Run("8_same_version_parsed_once", func(t *testing.T) {
		var logged int
		log := funcr.New(func(_, _ string) { logged++ }, funcr.Options{})
		s := &fakeOfferStore{t: t, synced: true, exists: true, item: offerConfigMap("u", "1", valid)}
		c := &committedOffer{store: s, log: log}
		first, _ := c.Current()
		if again, _ := c.Current(); again != first {
			t.Error("the same uid and resourceVersion was parsed again")
		}
		s.item = offerConfigMap("u2", "1", valid) // deleted and created again: a new uid
		if again, _ := c.Current(); again == first || mVCPU(again) != "4" {
			t.Error("a new uid with the same resourceVersion was not parsed again")
		}
		s.item = offerConfigMap("u3", "", valid)
		a, _ := c.Current()
		if b, _ := c.Current(); a == b {
			t.Error("an empty resourceVersion was memoised")
		}
		s.item = offerConfigMap("u4", "7", invalid)
		for i := 0; i < 3; i++ {
			if _, err := c.Current(); err == nil {
				t.Fatal("the invalid version read as valid")
			}
		}
		if logged != 1 {
			t.Errorf("the invalid version was logged %d times, want once", logged)
		}
	})
	t.Run("9_not_a_configmap", func(t *testing.T) {
		c := &committedOffer{store: &fakeOfferStore{t: t, synced: true, exists: true, item: &corev1.Secret{}}}
		if doc, err := c.Current(); err == nil || doc != nil {
			t.Fatalf("a Secret in the store = (%v, %v), want an error", doc, err)
		}
	})
}

// TestOfferEvents_EnqueueEveryOrganization: a change of the committed offer
// enqueues every Organization, a funnel one and a sovereign-admin one alike;
// a relist (same resourceVersion) enqueues nothing; changes coalesce; a
// failed list retries and is never "no Organization".
func TestOfferEvents_EnqueueEveryOrganization(t *testing.T) {
	cm := offerConfigMap("u", "1", nil)
	cm2 := offerConfigMap("u", "2", nil)
	for _, c := range []struct {
		name string
		fire func(toolscacheHandler)
		want int
	}{
		{"add", func(h toolscacheHandler) { h.OnAdd(cm, false) }, 1},
		{"update_new_version", func(h toolscacheHandler) { h.OnUpdate(cm, cm2) }, 1},
		{"relist_same_version", func(h toolscacheHandler) { h.OnUpdate(cm, cm.DeepCopy()) }, 0},
		{"delete", func(h toolscacheHandler) { h.OnDelete(cm) }, 1},
		{"two_changes_coalesce", func(h toolscacheHandler) { h.OnAdd(cm, false); h.OnUpdate(cm, cm2) }, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newOfferEvents()
			c.fire(e.handler())
			if got := len(e.ch); got != c.want {
				t.Errorf("pending events = %d, want %d", got, c.want)
			}
		})
	}

	t.Run("every_organization", func(t *testing.T) {
		funnel := &orgapi.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme", Labels: map[string]string{"openova.io/funnel": "true"}}}
		admin := &orgapi.Organization{ObjectMeta: metav1.ObjectMeta{Name: "beta"}}
		internal := &orgapi.Organization{ObjectMeta: metav1.ObjectMeta{Name: "gamma"}, Spec: orgapi.OrganizationSpec{Kind: "internal"}}
		r, _, _ := makeReconciler(t, funnel, admin, internal)
		e := newOfferEvents()
		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		defer q.ShutDown()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := r.offerSource(e.ch, func() { t.Error("retried after a list that worked") }).Start(ctx, q); err != nil {
			t.Fatal(err)
		}
		e.handler().OnAdd(cm, false)
		deadline := time.Now().Add(5 * time.Second)
		for q.Len() < 3 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		got := map[string]bool{}
		for q.Len() > 0 {
			req, _ := q.Get()
			got[req.Name] = true
			q.Done(req)
		}
		if len(got) != 3 || !got["acme"] || !got["beta"] || !got["gamma"] {
			t.Fatalf("enqueued %v, want acme, beta and gamma", got)
		}
	})

	t.Run("failed_list_retries", func(t *testing.T) {
		r, _, _ := makeReconciler(t, sampleOrg())
		r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("apiserver unavailable")
			},
		})
		retried := 0
		if got := r.organizationsForOffer(func() { retried++ })(context.Background(), cm); len(got) != 0 {
			t.Errorf("a failed list enqueued %v", got)
		}
		if retried != 1 {
			t.Errorf("a failed list retried %d times, want once", retried)
		}
	})
}

// toolscacheHandler is the handler offerEvents gives the informer.
type toolscacheHandler = interface {
	OnAdd(obj interface{}, isInInitialList bool)
	OnUpdate(oldObj, newObj interface{})
	OnDelete(obj interface{})
}

// TestNewOfferInformer_ListsTheOneConfigMapByName: the Role allows only the
// ConfigMap commerce-offer by its name, so every list and watch the informer
// sends names it by the field selector, in catalyst-system.
func TestNewOfferInformer_ListsTheOneConfigMapByName(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path+" watch="+r.URL.Query().Get("watch")+" "+r.URL.Query().Get("fieldSelector"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "true" {
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"kind":"ConfigMapList","apiVersion":"v1","metadata":{"resourceVersion":"7"},"items":[]}`))
	}))
	defer srv.Close()
	defer srv.CloseClientConnections()

	inf, err := newOfferInformer(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go inf.Run(ctx.Done())
	if !toolscache.WaitForCacheSync(ctx.Done(), inf.HasSynced) {
		t.Fatal("the informer did not sync")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got := append([]string(nil), seen...)
		mu.Unlock()
		if len(got) >= 2 || time.Now().After(deadline) {
			want := []string{
				"/api/v1/namespaces/catalyst-system/configmaps watch= metadata.name=commerce-offer",
				"/api/v1/namespaces/catalyst-system/configmaps watch=true metadata.name=commerce-offer",
			}
			if len(got) < 2 || got[0] != want[0] || got[1] != want[1] {
				t.Fatalf("requests = %q, want %q", got, want)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestWatchCommittedOffer_SetsTheSource: SetupWithManager gives a Reconciler
// with no OfferSource the informer's committed offer, which is unknown until
// the informer has synced; a given OfferSource is kept.
func TestWatchCommittedOffer_SetsTheSource(t *testing.T) {
	r, _, _ := makeReconciler(t)
	r.Offer = nil
	if err := r.SetupWithManager(offerTestManager(t)); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	if _, ok := r.Offer.(*committedOffer); !ok {
		t.Fatalf("Offer = %T, want the informer's committed offer", r.Offer)
	}
	if doc, err := r.Offer.Current(); err == nil || doc != nil {
		t.Errorf("before the informer synced = (%v, %v), want unknown", doc, err)
	}

	given := staticOffer{doc: offer.Default()}
	r2, _, _ := makeReconciler(t)
	r2.Offer = given
	if err := r2.SetupWithManager(offerTestManager(t)); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	if r2.Offer != OfferSource(given) {
		t.Errorf("Offer = %T, want the given source kept", r2.Offer)
	}
}

// TestWatchCommittedOffer_EventsEnqueueEveryOrganization: SetupWithManager
// with no OfferSource watches the ConfigMap the API server serves. Once the
// manager runs, Current() is the document served, and an ADDED and then a
// MODIFIED event of it each enqueue every Organization. A change of the DNS
// items, read by their name as well, enqueues every Organization too (CTL-824).
func TestWatchCommittedOffer_EventsEnqueueEveryOrganization(t *testing.T) {
	events, itemEvents := make(chan []byte, 4), make(chan []byte, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		events := map[string]chan []byte{
			"catalyst-system metadata.name=commerce-offer": events,
			"flux-system metadata.name=powerdns-dns-items": itemEvents,
		}[strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/"), "/configmaps")+" "+r.URL.Query().Get("fieldSelector")]
		if events == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") != "true" {
			_, _ = w.Write([]byte(`{"kind":"ConfigMapList","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		flush := func() {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-events:
				_, _ = w.Write(append(ev, '\n'))
				flush()
			}
		}
	}))
	// Registered first, so it runs after the manager below has stopped.
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	watchEvent := func(typ, rv, vcpu, memoryGB string) []byte {
		cm := offerConfigMap("u", rv, publishedOfferBody(t, vcpu, memoryGB, ""))
		cm.TypeMeta = metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"}
		obj, err := json.Marshal(cm)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := json.Marshal(struct {
			Type   string          `json:"type"`
			Object json.RawMessage `json:"object"`
		}{typ, obj})
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}

	scheme := watchScheme(t)
	rec := &recorder{seen: make(chan string, 64), started: make(chan struct{})}
	informers := &informertest.FakeInformers{Scheme: scheme, InformersByGVK: map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
		orgapi.GroupVersion.WithKind("Organization"): &controllertest.FakeInformer{},
		helmReleaseGVK:     &controllertest.FakeInformer{},
		gatewayGVK:         &controllertest.FakeInformer{},
		certificateGVK:     &controllertest.FakeInformer{},
		sourcehandover.GVK: &controllertest.FakeInformer{},
		userAccessGVK:      &controllertest.FakeInformer{},
		rbacv1.SchemeGroupVersion.WithKind("RoleBinding"): &controllertest.FakeInformer{},
	}}
	skip := true
	mgr, err := manager.New(&rest.Config{Host: srv.URL}, manager.Options{
		Scheme:     scheme,
		Logger:     funcr.New(rec.managerLog, funcr.Options{}),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
		NewCache:   func(*rest.Config, cache.Options) (cache.Cache, error) { return informers, nil },
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	// Each slug differs from its name, so a reconcile stops at the slug check,
	// which never requeues: every reconcile below is one an event enqueued.
	r, _, _ := makeReconciler(t, orgNamed("offer-a", "offer-a-held", ""), orgNamed("offer-b", "offer-b-held", ""))
	r.Log = funcr.New(rec.reconcilerLog, funcr.Options{})
	r.Offer = nil
	localSwitch(t, "http://powerdns.invalid:8081", "k")
	r.DNSItemsReader = claiming()
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-rec.started:
	case err := <-done:
		t.Fatalf("manager stopped before its controller started: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatalf("the controller did not start within 20s")
	}

	awaitOffer := func(vcpu string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			doc, err := r.Offer.Current()
			if err == nil && mVCPU(doc) == vcpu {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("Current() = (plan.m vcpu %q, %v) after 20s, want plan.m vcpu %q", mVCPU(doc), err, vcpu)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	awaitReconciles := func(n int) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			count := map[string]int{}
			for _, name := range rec.reconciled() {
				count[name]++
			}
			if count["offer-a"] == n && count["offer-b"] == n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("want each Organization reconciled %d times within 20s; reconciled: %v", n, rec.reconciled())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Synced with no ConfigMap: the default offer, and nothing enqueued.
	awaitOffer(mVCPU(offer.Default()))
	if got := rec.reconciled(); len(got) != 0 {
		t.Fatalf("reconciled %v before any event of the offer", got)
	}

	events <- watchEvent("ADDED", "2", "4", "8")
	awaitOffer("4")
	awaitReconciles(1)

	events <- watchEvent("MODIFIED", "3", "3", "6")
	awaitOffer("3")
	awaitReconciles(2)

	itemEvents <- []byte(`{"type":"ADDED","object":{"kind":"ConfigMap","apiVersion":"v1","metadata":{"namespace":"flux-system","name":"powerdns-dns-items","uid":"i","resourceVersion":"9"},"data":{"values.yaml":"{}"}}}`)
	awaitReconciles(3)
}

// offerTestManager is a manager that is never started, over fake informers.
func offerTestManager(t *testing.T) manager.Manager {
	t.Helper()
	scheme := watchScheme(t)
	informers := &informertest.FakeInformers{Scheme: scheme, InformersByGVK: map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
		orgapi.GroupVersion.WithKind("Organization"): &controllertest.FakeInformer{},
		helmReleaseGVK:     &controllertest.FakeInformer{},
		gatewayGVK:         &controllertest.FakeInformer{},
		certificateGVK:     &controllertest.FakeInformer{},
		sourcehandover.GVK: &controllertest.FakeInformer{},
		userAccessGVK:      &controllertest.FakeInformer{},
		rbacv1.SchemeGroupVersion.WithKind("RoleBinding"): &controllertest.FakeInformer{},
	}}
	skip := true
	mgr, err := manager.New(&rest.Config{Host: "http://127.0.0.1:1"}, manager.Options{
		Scheme:     scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
		NewCache:   func(*rest.Config, cache.Options) (cache.Cache, error) { return informers, nil },
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	return mgr
}

// TestReconcile_OfferUnknownWritesNothing: an offer that cannot be known
// fails the reconcile closed and requeues it after 30 seconds, writing no
// file at all; the same fixture with the offer known writes the Organization.
func TestReconcile_OfferUnknownWritesNothing(t *testing.T) {
	r, gs, _ := makeReconciler(t, sampleOrg())
	r.Offer = staticOffer{err: errors.New("the committed offer is not synced yet")}
	res, err := reconcileAcmeOnce(r)
	if err != nil || res.RequeueAfter != 30*time.Second {
		t.Fatalf("reconcile = (%+v, %v), want no error and a requeue after 30s", res, err)
	}
	var got orgapi.Organization
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); err != nil {
		t.Fatal(err)
	}
	if c := conditionOf(&got, "Ready"); c == nil || c.Status != "False" || c.Reason != "OfferUnknown" {
		t.Fatalf("Ready = %+v, want False OfferUnknown", c)
	}
	if n := committedUnder(gs, ""); n != 0 {
		t.Fatalf("an unknown offer wrote %d files", n)
	}

	r.Offer = staticOffer{doc: offer.Default()}
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatal(err)
	}
	if _, ok := committedFile(gs, "acme/catalyst-tenant/vcluster/resourcequota.yaml"); !ok {
		t.Fatal("the known offer did not write the plan-quota: the fixture proves nothing")
	}
}

// fullStatus is a status with every field set, as an Organization that has
// been Ready carries it.
func fullStatus() orgapi.OrganizationStatus {
	at := metav1.NewTime(time.Unix(1700000000, 0))
	return orgapi.OrganizationStatus{
		VCluster:      orgapi.VClusterStatus{Name: "acme", HostCluster: "hz-fsn-rtz-prod", Phase: "Ready"},
		KeycloakGroup: orgapi.KeycloakGroupStatus{ID: "g-1", Path: "/acme", Realm: "sovereign"},
		PerOrgRealm:   orgapi.PerOrgRealmStatus{RealmName: "acme", State: "Ready"},
		GiteaOrg:      orgapi.GiteaOrgStatus{Name: "acme", Repos: []string{"catalyst-tenant"}},
		IacBootstrap:  orgapi.IacBootstrapStatus{State: "Ready", RepoURL: "https://gitea.x.example/acme/iac", RobotUsername: "acme-robot"},
		Conditions: []orgapi.Condition{
			{Type: "Ready", Status: "True", Reason: "Provisioned", Message: "ready", LastTransitionTime: at},
			{Type: "PlanKnown", Status: "True", Reason: "InOffer", Message: "plan m is a package of the committed offer", LastTransitionTime: at},
			{Type: "TenantIdentity", Status: "True", Reason: "Ready", Message: "realm acme", LastTransitionTime: at},
		},
		ObservedGeneration: 1,
	}
}

// statusWithout is the status as JSON with the conditions of the given types
// taken out.
func statusWithout(t *testing.T, st orgapi.OrganizationStatus, types ...string) string {
	t.Helper()
	kept := []orgapi.Condition{}
	for _, c := range st.Conditions {
		drop := false
		for _, typ := range types {
			drop = drop || c.Type == typ
		}
		if !drop {
			kept = append(kept, c)
		}
	}
	st.Conditions = kept
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestReconcile_OfferUnknownKeepsTheStatus: while the committed offer is
// unknown (its informer not synced at start-up) the reconcile writes no file,
// changes Ready alone to False OfferUnknown and requeues after 30 seconds;
// the vcluster, the Keycloak group, the realm, the Gitea org, the IaC
// bootstrap, the other conditions and the observed generation stay as they
// were. When the offer arrives the next reconcile is Ready again.
func TestReconcile_OfferUnknownKeepsTheStatus(t *testing.T) {
	org := sampleOrg()
	org.Status = fullStatus()
	r, gs, _ := makeReconciler(t, org, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}, readyVClusterHR("acme"),
		boundaryLimitRange("acme"), boundaryResourceQuota("acme"), platformResourceQuota("acme"))
	store := &fakeOfferStore{t: t}
	r.Offer = &committedOffer{store: store}
	res, err := reconcileAcmeOnce(r)
	if err != nil || res.RequeueAfter != 30*time.Second {
		t.Fatalf("reconcile = (%+v, %v), want no error and a requeue after 30s", res, err)
	}
	if n := committedUnder(gs, ""); n != 0 {
		t.Fatalf("an unknown offer wrote %d files", n)
	}
	var got orgapi.Organization
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); err != nil {
		t.Fatal(err)
	}
	if c := conditionOf(&got, "Ready"); c == nil || c.Status != "False" || c.Reason != "OfferUnknown" || !strings.Contains(c.Message, "not synced") {
		t.Fatalf("Ready = %+v, want False OfferUnknown with the reason", c)
	}
	if want, have := statusWithout(t, fullStatus(), "Ready"), statusWithout(t, got.Status, "Ready"); have != want {
		t.Fatalf("an unknown offer changed more than Ready:\n have %s\n want %s", have, want)
	}
	if len(got.Status.Conditions) != len(fullStatus().Conditions) {
		t.Fatalf("conditions = %+v, want the seeded ones with Ready replaced", got.Status.Conditions)
	}

	store.synced, store.exists, store.item = true, true, offerConfigMap("u", "1", publishedOfferBody(t, "2", "4", ""))
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); err != nil {
		t.Fatal(err)
	}
	if c := conditionOf(&got, "Ready"); c == nil || c.Status != "True" {
		t.Fatalf("Ready once the offer arrived = %+v, want True", c)
	}
	if _, ok := committedFile(gs, "acme/catalyst-tenant/vcluster/resourcequota.yaml"); !ok {
		t.Fatal("the arrived offer did not write the plan-quota")
	}
}

// TestReconcile_PlanSlugNotALabelValueFailsClosed: the offer contract's
// plan-sku rule admits a trailing dash, so the package the controller picks
// itself may carry a slug that is not a label value: the smallest package an
// unknown slug falls to, or the top package an internal Organization with no
// plan takes. The reconcile then writes no file, sets PlanKnown (and Ready)
// False with reason InvalidPlanSlug and a message naming the slug, keeps the
// rest of the status and requeues after 30 seconds. On the same offer a
// package whose slug is a label value is written.
func TestReconcile_PlanSlugNotALabelValueFailsClosed(t *testing.T) {
	for _, c := range []struct {
		name, kind, plan, want string
		rename                 []string
	}{
		{"unknown_slug_falls_to_the_smallest", "customer", "zz", "pro-", []string{"plan.s", "plan.pro-"}},
		{"internal_without_plan_takes_the_top", "internal", "", "top-", []string{"plan.xl", "plan.top-"}},
		{"control_a_label_value", "customer", "m", "", []string{"plan.s", "plan.pro-"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			org := sampleOrg()
			org.Spec.Kind, org.Spec.PlanSlug = c.kind, c.plan
			org.Status = fullStatus()
			r, gs, _ := makeReconciler(t, org)
			r.Offer = &committedOffer{store: &fakeOfferStore{t: t, synced: true, exists: true,
				item: offerConfigMap("u", "1", publishedOfferBody(t, "2", "4", "", c.rename...))}}
			// An internal Organization engages tenant networking, so its first
			// pass only adds that finalizer and requeues at once.
			res, err := reconcileAcmeOnce(r)
			for i := 0; err == nil && res.Requeue && res.RequeueAfter == 0 && i < 3; i++ {
				res, err = reconcileAcmeOnce(r)
			}
			if err != nil {
				t.Fatal(err)
			}
			var got orgapi.Organization
			if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); err != nil {
				t.Fatal(err)
			}
			if c.want == "" {
				if _, ok := committedFile(gs, "acme/catalyst-tenant/vcluster/resourcequota.yaml"); !ok {
					t.Fatal("plan m on the same offer wrote no plan-quota: the fixture proves nothing")
				}
				return
			}
			if res.RequeueAfter != 30*time.Second {
				t.Errorf("reconcile = %+v, want a requeue after 30s", res)
			}
			if n := committedUnder(gs, ""); n != 0 {
				t.Errorf("a plan that is not a label value wrote %d files", n)
			}
			for _, typ := range []string{"PlanKnown", "Ready"} {
				cond := conditionOf(&got, typ)
				if cond == nil || cond.Status != "False" || cond.Reason != "InvalidPlanSlug" || !strings.Contains(cond.Message, `"`+c.want+`"`) {
					t.Errorf("%s = %+v, want False InvalidPlanSlug naming %q", typ, cond, c.want)
				}
			}
			if want, have := statusWithout(t, fullStatus(), "Ready", "PlanKnown"), statusWithout(t, got.Status, "Ready", "PlanKnown"); have != want {
				t.Errorf("the hold changed more than Ready and PlanKnown:\n have %s\n want %s", have, want)
			}
		})
	}
}

func committedUnder(gs *giteaServer, prefix string) int {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	n := 0
	for k := range gs.files {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

// TestReconcile_PublishedOfferSizesThePlanQuota: the controller sizes plan m
// by the shape the committed ConfigMap publishes (3 vCPU, 6 GB), not by the
// default offer (2 vCPU, 4 GB). Requests are the shape over 6 (CPU) and 3
// (memory), rounded up.
func TestReconcile_PublishedOfferSizesThePlanQuota(t *testing.T) {
	r, gs, _ := makeReconciler(t, sampleOrg())
	r.Offer = &committedOffer{store: &fakeOfferStore{t: t, synced: true, exists: true,
		item: offerConfigMap("u", "1", publishedOfferBody(t, "3", "6", ""))}}
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatal(err)
	}
	f, ok := committedFile(gs, "acme/catalyst-tenant/vcluster/resourcequota.yaml")
	if !ok {
		t.Fatal("no plan-quota committed")
	}
	var q struct {
		Metadata struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Hard map[string]string `json:"hard"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(f.content, &q); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"openova.io/plan-cap":               "cpu=3 memory=6Gi",
		"openova.io/plan-guaranteed-cpu":    "500m",
		"openova.io/plan-guaranteed-memory": "2048Mi",
	} {
		if got := q.Metadata.Annotations[k]; got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if got := q.Metadata.Labels["openova.io/plan"]; got != "m" {
		t.Errorf("openova.io/plan = %q, want m", got)
	}
	// spec.hard is the plan term of the published 3 vCPU / 6 GB (requests
	// 500m / 2048Mi, limits 3000m / 6144Mi), plus the vcluster's coredns
	// (20m / 64Mi, 1000m / 170Mi), plus the plan's included platform credit
	// (449m / 1409Mi, 2625m / 4096Mi).
	for k, want := range map[string]string{
		"requests.cpu":    "969m",
		"requests.memory": "3521Mi",
		"limits.cpu":      "6625m",
		"limits.memory":   "10410Mi",
	} {
		if got := q.Spec.Hard[k]; got != want {
			t.Errorf("spec.hard[%s] = %q, want %q", k, got, want)
		}
	}
	// The LimitRange defaults follow the same shape: a default limit of an
	// eighth of it (375m / 768Mi), a default request of that limit over the
	// overcommit, 6 for CPU and 3 for memory, rounded up (63m / 256Mi).
	lf, ok := committedFile(gs, "acme/catalyst-tenant/vcluster/limitrange.yaml")
	if !ok {
		t.Fatal("no LimitRange committed")
	}
	var lr struct {
		Spec struct {
			Limits []struct {
				Default        map[string]string `json:"default"`
				DefaultRequest map[string]string `json:"defaultRequest"`
			} `json:"limits"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(lf.content, &lr); err != nil {
		t.Fatal(err)
	}
	if len(lr.Spec.Limits) == 0 {
		t.Fatal("the LimitRange has no limits")
	}
	for k, want := range map[string]string{"cpu": "375m", "memory": "768Mi"} {
		if got := lr.Spec.Limits[0].Default[k]; got != want {
			t.Errorf("LimitRange default[%s] = %q, want %q", k, got, want)
		}
	}
	for k, want := range map[string]string{"cpu": "63m", "memory": "256Mi"} {
		if got := lr.Spec.Limits[0].DefaultRequest[k]; got != want {
			t.Errorf("LimitRange defaultRequest[%s] = %q, want %q", k, got, want)
		}
	}
	var org orgapi.Organization
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &org); err != nil {
		t.Fatal(err)
	}
	if c := conditionOf(&org, "PlanKnown"); c == nil || c.Status != "True" || c.Reason != "InOffer" {
		t.Errorf("PlanKnown = %+v, want True InOffer", c)
	}
}

// TestPlanKnownCondition: PlanKnown is True for a package of the committed
// offer and False otherwise, naming the package the quota is sized as: the
// offer's smallest, which a published offer may make plan.l.
func TestPlanKnownCondition(t *testing.T) {
	cheapL, err := offer.Parse(publishedOfferBody(t, "2", "4", "plan.l"))
	if err != nil {
		t.Fatal(err)
	}
	// big sells what the default offer calls plan.xl, and plan.xl is not sold.
	big, err := offer.Parse(publishedOfferBody(t, "2", "4", "plan.s", "plan.xl", "plan.big"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, kind, slug      string
		doc                   *offer.Document
		status, reason, name2 string
	}{
		{"in_offer", "customer", "m", cheapL, "True", "InOffer", ""},
		{"retired_flexi_reads_as_s", "customer", "flexi", cheapL, "True", "InOffer", ""},
		{"internal_without_plan_is_xl", "internal", "", cheapL, "True", "InOffer", ""},
		{"internal_without_plan_is_the_top_package", "internal", "", big, "True", "InOffer", ""},
		{"no_plan", "customer", " ", cheapL, "False", "NoPlanSlug", "plan.l"},
		{"unknown_plan", "customer", "zz", cheapL, "False", "UnknownPlanSlug", "plan.l"},
		{"unknown_plan_default_offer", "customer", "zz", offer.Default(), "False", "UnknownPlanSlug", "plan.s"},
		{"sold_only_by_the_published_offer", "customer", "big", big, "True", "InOffer", ""},
		{"sold_only_by_the_default_offer", "customer", "xl", big, "False", "UnknownPlanSlug", "plan.s"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := planKnownCondition(c.doc, c.kind, c.slug)
			if got.Type != "PlanKnown" || got.Status != c.status || got.Reason != c.reason {
				t.Fatalf("condition = %+v, want PlanKnown %s %s", got, c.status, c.reason)
			}
			if c.name2 != "" && !strings.HasSuffix(got.Message, " "+c.name2) {
				t.Errorf("message %q does not name the package it is sized as, %s", got.Message, c.name2)
			}
		})
	}

	t.Run("reconcile_reports_it", func(t *testing.T) {
		r, _, _ := makeReconciler(t, sampleOrgWithPlan("zz"))
		if _, err := reconcileAcmeOnce(r); err != nil {
			t.Fatal(err)
		}
		var org orgapi.Organization
		if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &org); err != nil {
			t.Fatal(err)
		}
		if c := conditionOf(&org, "PlanKnown"); c == nil || c.Status != "False" || c.Reason != "UnknownPlanSlug" {
			t.Errorf("PlanKnown = %+v, want False UnknownPlanSlug", c)
		}
	})
}

// TestReconcile_TwoRegionsCreditTheDatabaseStandbys: the controller hands the
// number of its regions to the plan-quota. On two regions the committed quota
// is larger by the two local standbys of the website's database (ADR-0054).
func TestReconcile_TwoRegionsCreditTheDatabaseStandbys(t *testing.T) {
	hard := func(ids ...string) corev1.ResourceList {
		r, gs, _ := makeReconciler(t, sampleOrg())
		r.Regions = regions.New(ids...)
		if _, err := reconcileAcmeOnce(r); err != nil {
			t.Fatal(err)
		}
		f, ok := committedFile(gs, "acme/catalyst-tenant/vcluster/resourcequota.yaml")
		if !ok {
			t.Fatalf("no plan-quota committed on regions %v", ids)
		}
		var q corev1.ResourceQuota
		if err := yaml.Unmarshal(f.content, &q); err != nil {
			t.Fatal(err)
		}
		return q.Spec.Hard
	}
	one, two := hard(testRegionA), hard(testRegionA, testRegionB)
	for _, name := range []corev1.ResourceName{"requests.cpu", "requests.memory", "limits.cpu", "limits.memory"} {
		a, b := one[name], two[name]
		if a.IsZero() || b.Cmp(a) <= 0 {
			t.Errorf("%s = %s on two regions and %s on one, want more on two", name, b.String(), a.String())
		}
	}
}
