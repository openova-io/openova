package openova

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/offerpub"
)

// offerConfigMap is the committed offer as the platform commits it.
func offerConfigMap(name string, version, hash, body string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: offerpub.ConfigMapNamespace, Name: name, Annotations: map[string]string{
			offerpub.VersionAnnotation: version, offerpub.HashAnnotation: hash}},
		Data: map[string]string{offerpub.DataKey: body},
	}
}

func hashOfVersion(n string) string { return "sha256:" + strings.Repeat(n, 64) }

func TestReadCommittedOffer(t *testing.T) {
	ctx := context.Background()
	t.Run("absent", func(t *testing.T) {
		_, ok, err := ReadCommittedOffer(ctx, k8sfake.NewSimpleClientset())
		if err != nil || ok {
			t.Fatalf("no ConfigMap: ok=%v err=%v, want none and no error", ok, err)
		}
	})
	t.Run("holds none", func(t *testing.T) {
		cs := k8sfake.NewSimpleClientset(offerConfigMap(offerpub.ConfigMapName, "", hashOfVersion("3"), `{"version":3}`))
		_, ok, err := ReadCommittedOffer(ctx, cs)
		if err != nil || ok {
			t.Fatalf("no version: ok=%v err=%v, want none and no error", ok, err)
		}
	})
	t.Run("held", func(t *testing.T) {
		cs := k8sfake.NewSimpleClientset(
			offerConfigMap("other", "9", hashOfVersion("9"), `{"version":9}`),
			offerConfigMap(offerpub.ConfigMapName, "3", hashOfVersion("3"), `{"version":3}`))
		c, ok, err := ReadCommittedOffer(ctx, cs)
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v, want the committed offer", ok, err)
		}
		if c.Version != 3 || c.Hash != hashOfVersion("3") || string(c.Body) != `{"version":3}` {
			t.Fatalf("read %+v, want version 3 of commerce-offer", c)
		}
	})
	t.Run("refused", func(t *testing.T) {
		cs := k8sfake.NewSimpleClientset()
		cs.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, offerpub.ConfigMapName, errors.New("no role"))
		})
		if _, ok, err := ReadCommittedOffer(ctx, cs); err == nil || ok {
			t.Fatalf("a refused read: ok=%v err=%v, want an error (never \"none\", which would write the default offer)", ok, err)
		}
	})
}

func TestReadCommittedOfferWithinRetries(t *testing.T) {
	ctx := context.Background()
	cs := k8sfake.NewSimpleClientset(offerConfigMap(offerpub.ConfigMapName, "3", hashOfVersion("3"), `{"version":3}`))
	calls := 0
	cs.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls <= 2 {
			return true, nil, apierrors.NewServiceUnavailable("starting")
		}
		return false, nil, nil
	})
	c, ok, err := ReadCommittedOfferWithin(ctx, cs, 5*time.Second, time.Millisecond)
	if err != nil || !ok || c.Version != 3 {
		t.Fatalf("after two failures: %+v ok=%v err=%v, want version 3", c, ok, err)
	}

	never := k8sfake.NewSimpleClientset()
	never.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("down")
	})
	if _, ok, err := ReadCommittedOfferWithin(ctx, never, 20*time.Millisecond, time.Millisecond); err == nil || ok {
		t.Fatalf("never answering: ok=%v err=%v, want an error", ok, err)
	}
}

func TestOfferWatchObserve(t *testing.T) {
	ctx := context.Background()
	old := time.Now().Add(-time.Hour)
	repo := newFakeRepo()
	repo.offers = []fakeOffer{{version: 3, hash: hashOfVersion("3"), createdAt: old}, {version: 4, hash: hashOfVersion("4"), createdAt: old}}
	reg := metrics.New()
	w := &OfferWatch{Repo: repo, Metrics: reg}

	w.Observe(ctx, offerConfigMap("other", "4", hashOfVersion("4"), `{}`))
	w.Observe(ctx, offerConfigMap(offerpub.ConfigMapName, "4", hashOfVersion("5"), `{}`))
	w.Observe(ctx, offerConfigMap(offerpub.ConfigMapName, "", hashOfVersion("4"), `{}`))
	if repo.offers[1].committed {
		t.Fatal("another ConfigMap, another hash or no version marked version 4")
	}
	w.Observe(ctx, offerConfigMap(offerpub.ConfigMapName, "4", hashOfVersion("4"), `{}`))
	w.Observe(ctx, offerConfigMap(offerpub.ConfigMapName, "4", hashOfVersion("4"), `{}`))
	if !repo.offers[1].committed || repo.offers[0].committed {
		t.Fatalf("offers %+v, want version 4 marked and version 3 (superseded) not", repo.offers)
	}
	if n := reg.Get(metricOfferCommitted, map[string]string{"result": "marked"}); n != 1 {
		t.Fatalf("marked %v times, want 1 (a second observation changes nothing)", n)
	}
	repo.offerErr = errors.New("db down")
	w.Observe(ctx, offerConfigMap(offerpub.ConfigMapName, "3", hashOfVersion("3"), `{}`))
	if n := reg.Get(metricOfferCommitted, map[string]string{"result": "error"}); n != 1 {
		t.Fatalf("a failed mark counted %v, want 1", n)
	}
}

// TestOfferWatchObserve_TheDefaultOffer: version 0, the platform's default
// offer, is handed to Import and marks no published version as committed.
func TestOfferWatchObserve_TheDefaultOffer(t *testing.T) {
	const body = `{"version":0}`
	hash := "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a" // of {}: the version is not hashed
	repo := newFakeRepo()
	repo.offerErr = errors.New("no published version to mark")
	reg := metrics.New()
	var got []offerpub.Committed
	w := &OfferWatch{Repo: repo, Metrics: reg, Import: func(_ context.Context, c offerpub.Committed) { got = append(got, c) }}
	w.Observe(context.Background(), offerConfigMap(offerpub.ConfigMapName, "0", hash, body))
	if len(got) != 1 || !got[0].IsDefault() {
		t.Fatalf("Import got %+v, want the default offer once", got)
	}
	if n := reg.Get(metricOfferCommitted, map[string]string{"result": "error"}); n != 0 {
		t.Fatalf("the default offer was marked as a published version (%v)", n)
	}
}

func TestOfferWatchCheckOpen(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo()
	reg := metrics.New()
	w := &OfferWatch{Repo: repo, Metrics: reg, Open: 15 * time.Minute}

	if w.CheckOpen(ctx) {
		t.Fatal("no publication is open when none was published")
	}
	repo.offers = []fakeOffer{{version: 4, hash: hashOfVersion("4"), createdAt: time.Now().Add(-time.Minute)}}
	if w.CheckOpen(ctx) {
		t.Fatal("a publication younger than Open is not open yet")
	}
	repo.offers[0].createdAt = time.Now().Add(-20 * time.Minute)
	if !w.CheckOpen(ctx) {
		t.Fatal("version 4 waited 20 minutes for the cluster and was not reported")
	}
	if g := reg.Get(metricOfferOpen, nil); g != 4 {
		t.Fatalf("open gauge %v, want 4", g)
	}
	repo.offers[0].committed = true
	if w.CheckOpen(ctx) {
		t.Fatal("a committed version is not open")
	}
	if g := reg.Get(metricOfferOpen, nil); g != 0 {
		t.Fatalf("open gauge %v after the cluster received it, want 0", g)
	}
	repo.offerErr = errors.New("db down")
	if w.CheckOpen(ctx) {
		t.Fatal("a failed read reported an open publication")
	}
}

// TestOfferWatchRunMarksWhatTheClusterHolds drives the informer: it lists the
// one ConfigMap by name (the Role grants get, list and watch on that name
// only, which needs the metadata.name field selector) and marks the version
// on add and on update.
func TestOfferWatchRunMarksWhatTheClusterHolds(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	repo := newFakeRepo()
	repo.offers = []fakeOffer{{version: 3, hash: hashOfVersion("3"), createdAt: old}, {version: 4, hash: hashOfVersion("4"), createdAt: old}}
	cs := k8sfake.NewSimpleClientset(offerConfigMap(offerpub.ConfigMapName, "3", hashOfVersion("3"), `{"version":3}`))
	var mu sync.Mutex
	var lists []string
	cs.PrependReactor("list", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		lists = append(lists, a.GetNamespace()+"|"+a.(k8stesting.ListAction).GetListRestrictions().Fields.String())
		return false, nil, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		(&OfferWatch{Client: cs, Repo: repo, Metrics: metrics.New()}).Run(ctx)
		close(done)
	}()
	committed := func(i int) bool {
		repo.mu.Lock()
		defer repo.mu.Unlock()
		return repo.offers[i].committed
	}
	waitFor(t, 10*time.Second, "version 3 marked on add", func() bool { return committed(0) })
	if _, err := cs.CoreV1().ConfigMaps(offerpub.ConfigMapNamespace).Update(context.Background(),
		offerConfigMap(offerpub.ConfigMapName, "4", hashOfVersion("4"), `{"version":4}`), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "version 4 marked on update", func() bool { return committed(1) })
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	want := offerpub.ConfigMapNamespace + "|metadata.name=" + offerpub.ConfigMapName
	if len(lists) == 0 {
		t.Fatal("the watch never listed")
	}
	for _, l := range lists {
		if l != want {
			t.Fatalf("listed %q, want %q (the Role allows that name only)", l, want)
		}
	}
}
