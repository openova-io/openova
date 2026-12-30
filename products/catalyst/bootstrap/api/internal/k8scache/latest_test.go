package k8scache

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func latestFactory() *Factory {
	return &Factory{cfg: Config{EventBufferSize: 1}, log: quietLogger(), subscribers: map[int64]*subscriber{}}
}

// podEvent is an event of the pod acme/name whose label step is step.
func podEvent(typ EventType, name, step string) Event {
	o := newPod("acme", name)
	o.SetLabels(map[string]string{"step": step})
	return Event{Cluster: "region-a", Kind: "pod", Type: typ, Object: o}
}

// evaluatorEvent is a row of the evaluators: result of policy for the
// Deployment acme/name.
func evaluatorEvent(policy, name, result string) Event {
	return Event{Cluster: "region-a", Kind: KindComplianceEvaluator, Type: EventModified, Object: &unstructured.Unstructured{Object: map[string]any{
		"policy": policy, "namespace": "acme", "result": result, "resource": map[string]any{"kind": "Deployment", "name": name}}}}
}

// receive reads one event, or fails.
func receive(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("the channel is closed; want an event")
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event within 5s")
	}
	return Event{}
}

// holdFirst publishes a pod and returns once the queue handed it to the
// consumer's channel, so that every event published afterwards waits.
func holdFirst(t *testing.T, f *Factory) {
	t.Helper()
	f.fanout(podEvent(EventAdded, "first", ""))
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.subMu.Lock()
		waiting := 0
		for _, s := range f.subscribers {
			s.latest.mu.Lock()
			waiting += len(s.latest.order)
			s.latest.mu.Unlock()
		}
		f.subMu.Unlock()
		if waiting == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the first event was not taken within 5s")
		}
		time.Sleep(time.Millisecond)
	}
}

// A consumer that reads nothing during a burst receives every subject once, in
// the order the subjects first changed, each with its newest event; the
// producer never waits and nothing is counted as dropped.
func TestSubscribeLatestLosesNoSubject(t *testing.T) {
	f := latestFactory()
	ch, unsub := f.SubscribeLatest("keeper", map[string]struct{}{"pod": {}})
	defer unsub()
	holdFirst(t, f)
	const pods, rounds = 500, 4
	for round := range rounds {
		for i := range pods {
			f.fanout(podEvent(EventModified, "p"+strconv.Itoa(i), strconv.Itoa(round)))
		}
	}
	f.fanout(Event{Cluster: "region-a", Kind: "secret", Type: EventAdded, Object: newPod("acme", "other-kind")})
	if got := receive(t, ch).Object.GetName(); got != "first" {
		t.Fatalf("the first event is %q; want first", got)
	}
	for i := range pods {
		ev := receive(t, ch)
		if want := "p" + strconv.Itoa(i); ev.Object.GetName() != want || ev.Object.GetLabels()["step"] != strconv.Itoa(rounds-1) {
			t.Fatalf("event %d is %s step %s; want %s with the newest step", i, ev.Object.GetName(), ev.Object.GetLabels()["step"], want)
		}
	}
	select {
	case ev := <-ch:
		t.Fatalf("one event more: %s %s", ev.Kind, ev.Object.GetName())
	case <-time.After(50 * time.Millisecond):
	}
	if got := f.Dropped("keeper"); got != 0 {
		t.Fatalf("Dropped is %d; want 0", got)
	}
}

// A deletion is delivered also when the object came back before the consumer
// read it, and what was waiting before the deletion is not.
func TestSubscribeLatestKeepsADeletionBeforeWhatFollows(t *testing.T) {
	f := latestFactory()
	ch, unsub := f.SubscribeLatest("keeper", nil)
	defer unsub()
	holdFirst(t, f)
	f.fanout(podEvent(EventModified, "back", "1"))
	f.fanout(podEvent(EventDeleted, "back", "1"))
	f.fanout(podEvent(EventAdded, "back", "2"))
	f.fanout(podEvent(EventModified, "back", "3"))
	f.fanout(podEvent(EventModified, "gone", "1"))
	f.fanout(podEvent(EventDeleted, "gone", "2"))
	receive(t, ch) // first
	for _, want := range []struct {
		typ        EventType
		name, step string
	}{{EventDeleted, "back", "1"}, {EventModified, "back", "3"}, {EventDeleted, "gone", "2"}} {
		ev := receive(t, ch)
		if ev.Type != want.typ || ev.Object.GetName() != want.name || ev.Object.GetLabels()["step"] != want.step {
			t.Fatalf("got %s %s step %s; want %+v", ev.Type, ev.Object.GetName(), ev.Object.GetLabels()["step"], want)
		}
	}
}

// Rows of the evaluators have no metadata.name: the subject of a row is its
// policy on its object, and an event that names nothing replaces no other.
func TestSubscribeLatestSubjects(t *testing.T) {
	f := latestFactory()
	ch, unsub := f.SubscribeLatest("keeper", nil)
	defer unsub()
	holdFirst(t, f)
	f.fanout(evaluatorEvent("hpa", "shop", "fail"))
	f.fanout(evaluatorEvent("otel", "shop", "fail"))
	f.fanout(evaluatorEvent("hpa", "desk", "fail"))
	f.fanout(evaluatorEvent("hpa", "shop", "pass"))
	elsewhere := evaluatorEvent("hpa", "shop", "error")
	elsewhere.Cluster = "region-b"
	f.fanout(elsewhere)
	f.fanout(Event{Cluster: "region-a", Kind: "pod", Type: EventModified, Object: newPod("acme", "")})
	f.fanout(Event{Cluster: "region-a", Kind: "pod", Type: EventModified, Object: newPod("acme", "")})
	receive(t, ch) // first
	for _, want := range []string{"region-a hpa shop pass", "region-a otel shop fail", "region-a hpa desk fail", "region-b hpa shop error"} {
		ev := receive(t, ch)
		policy, _, _ := unstructured.NestedString(ev.Object.Object, "policy")
		name, _, _ := unstructured.NestedString(ev.Object.Object, "resource", "name")
		result, _, _ := unstructured.NestedString(ev.Object.Object, "result")
		if got := ev.Cluster + " " + policy + " " + name + " " + result; got != want {
			t.Fatalf("got %q; want %q", got, want)
		}
	}
	for range 2 {
		if ev := receive(t, ch); ev.Kind != "pod" {
			t.Fatalf("got the kind %s; want the two events without a name", ev.Kind)
		}
	}
}

// Producers publish while the consumer reads and then unsubscribes without
// reading on: every subject ends at its newest event, the channel closes, and a
// later publish reaches nobody.
func TestSubscribeLatestConcurrentAndUnsubscribe(t *testing.T) {
	f := latestFactory()
	ch, unsub := f.SubscribeLatest("keeper", nil)
	const producers, pods, rounds = 4, 20, 50
	var wg sync.WaitGroup
	for p := range producers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := range rounds {
				for i := range pods {
					f.fanout(podEvent(EventModified, strconv.Itoa(p)+"-"+strconv.Itoa(i), strconv.Itoa(round)))
				}
			}
		}()
	}
	last := map[string]int{}
	for final := 0; final < producers*pods; {
		ev := receive(t, ch)
		step, _ := strconv.Atoi(ev.Object.GetLabels()["step"])
		if before, ok := last[ev.Object.GetName()]; ok && step <= before {
			t.Fatalf("%s went from step %d to %d", ev.Object.GetName(), before, step)
		}
		last[ev.Object.GetName()] = step
		if step == rounds-1 {
			final++
		}
	}
	wg.Wait()
	holdFirst(t, f) // one event is offered and never read
	unsub()
	unsub()
	f.fanout(podEvent(EventModified, "late", ""))
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.Object.GetName() != "first" {
				t.Fatalf("got %s after the unsubscribe", ev.Object.GetName())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the channel did not close within 5s of the unsubscribe")
		}
	}
}
