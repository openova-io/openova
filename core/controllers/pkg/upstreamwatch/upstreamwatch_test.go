package upstreamwatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/pkg/upstream/switched"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch/upstreamwatchtest"
)

const (
	origin = "origin.example.org"
	local  = "registry.sovereign.example"
)

func variables(rv, consume string, more ...string) *corev1.ConfigMap {
	cm := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "flux-system", Name: "sovereign-variables", ResourceVersion: rv},
		Data:       map[string]string{"SOVEREIGN_CONSUME": consume, "LOCAL_REGISTRY_HOST": local},
	}
	for i := 0; i+1 < len(more); i += 2 {
		cm.Data[more[i]] = more[i+1]
	}
	return cm
}

type fakeStore struct {
	synced bool
	item   interface{}
	err    error
}

func (s fakeStore) HasSynced() bool { return s.synced }

func (s fakeStore) GetByKey(string) (interface{}, bool, error) { return s.item, s.item != nil, s.err }

func TestDocument(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store fakeStore
		want  string // "" = an error
	}{
		{"not synced", fakeStore{item: variables("1", "local")}, ""},
		{"a read that fails", fakeStore{synced: true, err: errors.New("boom")}, ""},
		{"another type", fakeStore{synced: true, item: "x"}, ""},
		{"local without a host", fakeStore{synced: true, item: variables("1", "local", "LOCAL_REGISTRY_HOST", "")}, ""},
		{"absent", fakeStore{synced: true}, origin},
		{"origin", fakeStore{synced: true, item: variables("1", "origin")}, origin},
		{"local", fakeStore{synced: true, item: variables("1", "local")}, local},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := (&document{store: tc.store, configured: origin, client: fake.NewSimpleClientset(), record: switched.New("test")}).ImageRegistry()
			if (err != nil) != (tc.want == "") || got.Host != tc.want {
				t.Fatalf("ImageRegistry = %+v, %v; want %q", got, err, tc.want)
			}
			if errors.Is(err, ErrNotSynced) == tc.store.synced {
				t.Fatalf("error %v: ErrNotSynced must be the answer exactly while the store is not synced", err)
			}
		})
	}
}

// TestTheDocumentMissingAfterTheSwitch: a new process that finds no document
// answers what the record says, and only a fault of the document itself is
// reported on the objects.
func TestTheDocumentMissingAfterTheSwitch(t *testing.T) {
	cs := fake.NewSimpleClientset()
	fail := false
	cs.PrependReactor("*", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return fail, nil, errors.New("boom")
	})
	// Every call is a new process.
	answer := func(item interface{}) (string, error) {
		d := &document{store: fakeStore{synced: true, item: item}, configured: origin, client: cs, record: switched.New("test")}
		reg, err := d.ImageRegistry()
		return reg.Host, err
	}
	expect := func(when string, item interface{}, want string, passes bool) {
		t.Helper()
		got, err := answer(item)
		if got != want || (err != nil) != (want == "") || Passes(err) != passes {
			t.Fatalf("%s: %q, %v (passes %v); want %q, passes %v", when, got, err, Passes(err), want, passes)
		}
	}
	noKey := variables("1", "")
	fail = true
	expect("the switch that cannot be put on record", variables("1", "local"), "", true)
	expect("missing, the record cannot be read", nil, "", true)
	expect("not switched, the record cannot be read", variables("1", "origin"), origin, false)
	fail = false
	expect("missing before the switch", nil, origin, false)
	expect("without the key before the switch", noKey, origin, false)
	expect("switched, without a host", variables("1", "local", "LOCAL_REGISTRY_HOST", ""), "", false)
	expect("missing after the switch", nil, "", true)
	expect("without the key after the switch", noKey, "", true)
	expect("switched", variables("1", "local"), local, false)
	expect("the way back", variables("1", "origin"), origin, false)
	expect("missing after the way back", nil, origin, false)
}

func TestOnlyAChangeOfTheRegistryIsAnEvent(t *testing.T) {
	ev := make(events, 1)
	h := ev.handler()
	pending := func() bool {
		select {
		case <-ev:
			return true
		default:
			return false
		}
	}
	h.OnUpdate(variables("1", "origin"), variables("2", "origin", "MAIL_MODE", "relay"))
	if pending() {
		t.Error("a change of another key is an event")
	}
	h.OnUpdate(variables("2", "origin"), variables("3", "local"))
	h.OnUpdate(variables("3", "local"), variables("4", "origin")) // must not block
	if !pending() {
		t.Error("the switch is no event")
	}
	if pending() {
		t.Error("two changes before one was read are two events")
	}
	h.OnDelete(variables("4", "origin"))
	if !pending() {
		t.Error("the delete is no event")
	}
}

func TestAFailedListIsMappedAgain(t *testing.T) {
	retried := 0
	list := func(context.Context) ([]reconcile.Request, error) { return nil, errors.New("boom") }
	if got := everyObject(list, func() { retried++ }, logr.Discard())(context.Background(), nil); got != nil || retried != 1 {
		t.Fatalf("a failed list gave %v and %d retries, want none and 1", got, retried)
	}
}

// TestWatchEnqueuesEveryObjectAfterTheSwitch runs the watch in a manager
// against an API server that first holds the document before the switch and
// then sends the switched one: the objects are enqueued again and the Source
// answers the local host.
func TestWatchEnqueuesEveryObjectAfterTheSwitch(t *testing.T) {
	srv := upstreamwatchtest.Serve(t, variables("1", "origin").Data, variables("2", "local").Data)

	mgr, err := ctrl.NewManager(&rest.Config{Host: srv.URL()}, ctrl.Options{
		NewCache:               func(*rest.Config, cache.Options) (cache.Cache, error) { return &informertest.FakeInformers{}, nil },
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	list := func(context.Context) ([]reconcile.Request, error) {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "one"}}, {NamespacedName: types.NamespacedName{Name: "two"}}}, nil
	}
	src, watch, err := Watch(mgr, "test", origin, list, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.ImageRegistry(); !errors.Is(err, ErrNotSynced) {
		t.Fatalf("before the manager runs: %v, want ErrNotSynced", err)
	}
	seen := make(chan string, 16)
	skip := true
	c, err := controller.New("upstreamwatch", mgr, controller.Options{
		SkipNameValidation: &skip,
		Reconciler: reconcile.Func(func(_ context.Context, r reconcile.Request) (reconcile.Result, error) {
			reg, err := src.ImageRegistry()
			if err != nil {
				return reconcile.Result{}, err
			}
			seen <- r.Name + " " + reg.Host
			return reconcile.Result{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Watch(watch); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})
	expect := func(host string) {
		t.Helper()
		want := map[string]bool{"one " + host: true, "two " + host: true}
		deadline := time.After(20 * time.Second)
		for len(want) > 0 {
			select {
			case got := <-seen:
				if !want[got] {
					t.Fatalf("reconciled %q, want one of %v", got, want)
				}
				delete(want, got)
			case <-deadline:
				t.Fatalf("not reconciled within 20s: %v", want)
			}
		}
	}
	expect(origin)
	srv.Switch()
	expect(local)
	if n := srv.Foreign(); n != 0 {
		t.Errorf("%d requests outside the one named ConfigMap", n)
	}
}
