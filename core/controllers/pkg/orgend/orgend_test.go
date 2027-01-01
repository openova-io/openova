package orgend

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

type bus struct {
	sent []*natsbus.Event
	away bool
}

var errAway = errors.New("the bus is away")

func (b *bus) Publish(_ context.Context, _ string, ev *natsbus.Event) error {
	if b.away {
		return errAway
	}
	b.sent = append(b.sent, ev)
	return nil
}

type fixture struct {
	client.Client
	*Relay
	bus *bus
	at  time.Time
}

func organization(uid types.UID, created time.Time) *metav1.PartialObjectMetadata {
	o := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "acme", UID: uid, CreationTimestamp: metav1.NewTime(created)}}
	o.SetGroupVersionKind(organizationGVK)
	return o
}

func namespace(uid types.UID, created time.Time) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme", UID: uid, CreationTimestamp: metav1.NewTime(created)}}
}

var start = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func newFixture(t *testing.T, objs ...client.Object) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	scheme.AddKnownTypeWithName(organizationGVK, &metav1.PartialObjectMetadata{})
	objs = append(objs, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ctl", Name: ConfigMapName}})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	f := &fixture{Client: c, bus: &bus{}, at: start}
	f.Relay = &Relay{Outbox: &Outbox{Writer: c, Reader: c, Namespace: "ctl", Now: func() time.Time { return f.at }}, Publisher: f.bus}
	return f
}

func (f *fixture) record(t *testing.T) {
	t.Helper()
	if err := f.Record(t.Context(), "acme", "record-1", "org-1"); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) send(t *testing.T) {
	t.Helper()
	if err := f.Send(t.Context(), "acme.org-1"); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) left(t *testing.T) int {
	t.Helper()
	cm, err := f.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return len(cm.Data)
}

func (f *fixture) want(t *testing.T, ids ...string) {
	t.Helper()
	var got []string
	for _, ev := range f.bus.sent {
		got = append(got, ev.ID)
	}
	if len(got) != len(ids) {
		t.Fatalf("sent %v, want %v", got, ids)
	}
	for i := range ids {
		if got[i] != ids[i] {
			t.Fatalf("sent %v, want %v", got, ids)
		}
	}
}

// A product registers itself until its namespace is gone: the last event
// waits for that.
func TestTheLastEventComesAfterTheNamespace(t *testing.T) {
	f := newFixture(t, organization("org-1", start.Add(-time.Hour)), namespace("ns-1", start.Add(-time.Hour)))
	f.record(t)
	f.at = start.Add(time.Minute)
	f.record(t) // a later pass of the deletion
	f.send(t)
	f.send(t)
	f.want(t, "org-1-start")
	if !f.bus.sent[0].Timestamp.Equal(start) {
		t.Errorf("the first event has the time %v, want that of the deletion, %v", f.bus.sent[0].Timestamp, start)
	}
	if err := f.Delete(t.Context(), organization("org-1", start)); err != nil {
		t.Fatal(err)
	}
	f.send(t)
	f.want(t, "org-1-start")
	if err := f.Delete(t.Context(), namespace("ns-1", start)); err != nil {
		t.Fatal(err)
	}
	f.at = start.Add(10 * time.Minute)
	f.send(t)
	f.send(t)
	f.want(t, "org-1-start", "org-1-end")
	if !f.bus.sent[1].Timestamp.Equal(f.at) {
		t.Errorf("the last event has the time %v, want %v", f.bus.sent[1].Timestamp, f.at)
	}
	if n := f.left(t); n != 0 {
		t.Errorf("%d entries are left", n)
	}
}

// The name is taken again before the bus is back: the event is not later than
// the new Organization, which keeps what it registers.
func TestTheLastEventIsNotLaterThanANewOrganizationOfTheName(t *testing.T) {
	created := start.Add(time.Minute)
	for name, tc := range map[string]struct {
		objects []client.Object
		want    time.Time
	}{
		"a new Organization":                      {[]client.Object{organization("org-2", created)}, created},
		"a new Organization with its namespace":   {[]client.Object{organization("org-2", created), namespace("ns-2", created.Add(time.Second))}, created},
		"a new namespace":                         {[]client.Object{namespace("ns-2", created)}, created},
		"a new Organization, the old namespace":   {[]client.Object{organization("org-2", created), namespace("ns-1", start.Add(-time.Hour))}, created},
		"neither":                                 {nil, start.Add(time.Hour)},
		"a new one from a clock that is in front": {[]client.Object{organization("org-2", start.Add(2*time.Hour))}, start.Add(time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, namespace("ns-1", start.Add(-time.Hour)))
			f.record(t)
			if err := f.Delete(t.Context(), namespace("ns-1", start)); err != nil {
				t.Fatal(err)
			}
			for _, o := range tc.objects {
				if err := f.Create(t.Context(), o); err != nil {
					t.Fatal(err)
				}
			}
			f.at = start.Add(time.Hour)
			f.send(t)
			f.want(t, "org-1-end")
			if got := f.bus.sent[0].Timestamp; !got.Equal(tc.want) {
				t.Errorf("the event has the time %v, want %v", got, tc.want)
			}
		})
	}
}

// Two Organizations that end do not take each other's entry.
func TestEachEndHasItsOwnEntry(t *testing.T) {
	f := newFixture(t)
	f.record(t)
	if err := f.Record(t.Context(), "acme", "record-2", "org-2"); err != nil {
		t.Fatal(err)
	}
	f.send(t)
	f.want(t, "org-1-end")
	if n := f.left(t); n != 1 {
		t.Errorf("%d entries are left, want that of the second end", n)
	}
}

// While the bus is away the entry stays as it is, for the first event and for
// the last one, and a relay that knows nothing of the earlier tries sends it
// once the bus is back.
func TestAnEndWaitsForTheBus(t *testing.T) {
	f := newFixture(t, organization("org-1", start.Add(-time.Hour)), namespace("ns-1", start.Add(-time.Hour)))
	f.record(t)
	waits := func() {
		t.Helper()
		f.bus.away = true
		for range 3 {
			if err := f.Send(t.Context(), "acme.org-1"); !errors.Is(err, errAway) {
				t.Fatalf("a send without the bus answers %v, want that it is away", err)
			}
		}
		if n := f.left(t); n != 1 {
			t.Fatalf("%d entries are left while the bus is away, want the one", n)
		}
		f.bus.away = false
		f.Relay = &Relay{Outbox: f.Outbox, Publisher: f.bus} // the controller started again
		f.send(t)
	}
	waits()
	f.want(t, "org-1-start")
	for _, o := range []client.Object{organization("org-1", start), namespace("ns-1", start)} {
		if err := f.Delete(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	waits()
	f.want(t, "org-1-start", "org-1-end")
	if n := f.left(t); n != 0 {
		t.Errorf("%d entries are left after the last event", n)
	}
}

// deafWriter loses the writes: the controller ends after the bus has the event
// and before the outbox says so.
type deafWriter struct{ client.Writer }

func (deafWriter) Update(context.Context, client.Object, ...client.UpdateOption) error {
	return errors.New("the controller ended")
}

// What was sent and not noted is sent again under the same id, by which the
// bus and the receivers know it.
func TestAnEndThatWasNotNotedKeepsItsID(t *testing.T) {
	f := newFixture(t)
	f.record(t)
	whole := f.Writer
	f.Writer = deafWriter{whole}
	if err := f.Send(t.Context(), "acme.org-1"); err == nil {
		t.Fatal("a send that is not noted must be tried again")
	}
	f.Writer = whole
	f.send(t)
	f.want(t, "org-1-end", "org-1-end")
	if n := f.left(t); n != 0 {
		t.Errorf("%d entries are left", n)
	}
}
