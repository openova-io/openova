package k8scache

import (
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// SubscribeLatest registers a consumer inside this process that keeps state
// from the events and may lose no subject: the compliance aggregator and the
// evaluator engine. Subscribe serves a browser, for which a dropped event is
// followed by the next one; here a dropped event of a quiet object would be
// missing for good.
//
// A slow consumer finds, per subject, the newest event instead of every one
// (latest wins): an event replaces the waiting one of its subject, and no event
// of another subject is pushed out. A deletion is kept beside the event that
// follows it, so an object deleted and created again is seen as both. So at
// most two events wait per subject, whatever the length of the burst, and the
// producer never waits. Events of one subject arrive in their order; between
// subjects there is no order, as there is none between two informers.
//
// The returned func ends the subscription and closes the channel; a consumer
// that stopped reading does not hold it up. kinds is as for Subscribe.
func (f *Factory) SubscribeLatest(user string, kinds map[string]struct{}) (<-chan Event, func()) {
	q := &latestQueue{
		user:    user,
		waiting: map[eventSubject]*waitingEvents{},
		wake:    make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	out := make(chan Event)
	f.subMu.Lock()
	f.nextSubID++
	id := f.nextSubID
	f.subscribers[id] = &subscriber{id: id, kinds: kinds, user: user, latest: q}
	count := len(f.subscribers)
	f.subMu.Unlock()
	metricSubscribers.Set(float64(count))
	f.log.Info("k8scache: subscriber connected, latest event per subject",
		"id", id, "user", user, "kinds", len(kinds), "total", count)
	go q.run(out)
	return out, sync.OnceFunc(func() {
		f.subMu.Lock()
		delete(f.subscribers, id)
		count := len(f.subscribers)
		f.subMu.Unlock()
		close(q.done)
		metricSubscribers.Set(float64(count))
		f.log.Info("k8scache: subscriber disconnected", "id", id, "total", count)
	})
}

// eventSubject is what an event is about. seq is 0 but for an event whose
// object has no name: each of those is a subject of its own, never replaced.
type eventSubject struct {
	cluster, kind, policy, objectKind, namespace, name string
	seq                                                uint64
}

// subjectOf returns the subject of ev: its object, or for a row of the
// evaluators the check of an object, the key under which the read model keeps
// the row (adapters.Evaluator.SourceKey).
func subjectOf(ev Event) eventSubject {
	s := eventSubject{cluster: ev.Cluster, kind: ev.Kind}
	if ev.Object == nil {
		return s
	}
	if ev.Kind == KindComplianceEvaluator {
		s.policy, _, _ = unstructured.NestedString(ev.Object.Object, "policy")
		s.objectKind, _, _ = unstructured.NestedString(ev.Object.Object, "resource", "kind")
		s.namespace, _, _ = unstructured.NestedString(ev.Object.Object, "namespace")
		s.name, _, _ = unstructured.NestedString(ev.Object.Object, "resource", "name")
		return s
	}
	s.namespace, s.name = ev.Object.GetNamespace(), ev.Object.GetName()
	return s
}

// waitingEvents are the events of one subject the consumer has not received:
// its deletion, then the newest event after it.
type waitingEvents struct {
	deleted, latest *Event
}

// latestQueue holds the waiting events of one SubscribeLatest consumer. A
// subject keeps its place when a newer event replaces its waiting one, so a
// busy subject never delays itself or a quiet one.
type latestQueue struct {
	user string
	wake chan struct{} // holds one token when put added a subject
	done chan struct{} // closed when the subscription ended

	mu      sync.Mutex
	seq     uint64
	order   []eventSubject
	waiting map[eventSubject]*waitingEvents
}

// put records ev; it never waits on the consumer.
func (q *latestQueue) put(ev Event) {
	s := subjectOf(ev)
	q.mu.Lock()
	defer q.mu.Unlock()
	if s.name == "" {
		q.seq++
		s.seq = q.seq
	}
	w, ok := q.waiting[s]
	if !ok {
		w = &waitingEvents{}
		q.waiting[s] = w
		q.order = append(q.order, s)
		metricLatestWaiting.WithLabelValues(q.user).Set(float64(len(q.order)))
	}
	if ev.Type == EventDeleted {
		w.deleted, w.latest = &ev, nil
	} else {
		w.latest = &ev
	}
	select {
	case q.wake <- struct{}{}:
	default: // the token of an earlier put is still there
	}
}

// take removes the first subject and returns its waiting events in order.
func (q *latestQueue) take() (waitingEvents, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.order) == 0 {
		return waitingEvents{}, false
	}
	s := q.order[0]
	q.order = q.order[1:]
	w := q.waiting[s]
	delete(q.waiting, s)
	metricLatestWaiting.WithLabelValues(q.user).Set(float64(len(q.order)))
	return *w, true
}

// run hands the waiting events to the consumer until the subscription ends,
// then closes out.
func (q *latestQueue) run(out chan<- Event) {
	defer close(out)
	for {
		w, ok := q.take()
		if !ok {
			select {
			case <-q.wake:
				continue
			case <-q.done:
				return
			}
		}
		for _, ev := range []*Event{w.deleted, w.latest} {
			if ev == nil {
				continue
			}
			select {
			case out <- *ev:
			case <-q.done:
				return
			}
		}
	}
}
