package compliance

import (
	"reflect"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// NamespaceRereadBound is how long an owed re-read of the namespaces waits for
// the watch loop to be idle: a stream of events that never lets it be idle still
// gets one re-read per bound (CMP-068).
const NamespaceRereadBound = 30 * time.Second

// NamespaceSource is the cache the re-read lists the namespaces from, and whose
// count of the events it dropped for AggregatorSubscriber tells that a re-read is
// owed: a *k8scache.Factory in catalyst-api.
type NamespaceSource interface {
	Clusters() []string
	List(clusterID, kindName string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error)
	Dropped(user string) uint64
}

// NamespaceReread re-reads the namespaces of every cluster into the read model
// (CMP-068). The read model learns of a namespace only from events, and three
// never come: a namespace hydrated from the disk snapshot and found unchanged is
// a resync, which an informer with no resync period passes to no subscriber; one
// listed before the subscription reached no one; and one the fanout dropped is
// not sent again. So the namespaces are re-read once at the start of the watch,
// and a drop only makes a re-read owed: it runs once the watch loop is idle, or
// NamespaceRereadBound after the drop under a stream that is never idle. A
// re-read publishes only the namespaces whose finding changed. The watch loop
// owns it: no method may be called from two goroutines.
type NamespaceReread struct {
	src     NamespaceSource
	model   *ReadModel
	judge   Adapter // the adapter of pod security: what it finds of a namespace is compared with what the model shows
	check   string  // the check of judge's findings
	now     func() time.Time
	publish func(cluster, kind string, current, gone []Subject)

	dropped uint64    // the count of dropped events when it was last read
	owed    bool      // a re-read is owed since a drop
	since   time.Time // the instant of the first drop the owed re-read covers
}

// StartNamespaceReread reads the count of dropped events and re-reads the
// namespaces the cache held before the subscription; it is called by the watch
// loop right after it subscribed as AggregatorSubscriber. publish receives the
// changed subjects of one cluster and the kind of change they are
// (ChangeKind("namespace")); now is the clock of NamespaceRereadBound and of the
// events the re-read applies.
func StartNamespaceReread(src NamespaceSource, model *ReadModel, judge Adapter, check string, now func() time.Time, publish func(cluster, kind string, current, gone []Subject)) *NamespaceReread {
	r := &NamespaceReread{src: src, model: model, judge: judge, check: check, now: now, publish: publish}
	r.dropped = src.Dropped(AggregatorSubscriber)
	r.Sweep()
	return r
}

// Observe is called by the watch loop after each event it handled, with the
// number of events still waiting in its channel (backlog). A drop since the last
// read of the count makes a re-read owed; an owed re-read runs when backlog is
// zero, so a burst is not made worse by it, or once NamespaceRereadBound has
// passed since the first drop it covers. The count is read before the re-read
// runs, so an event dropped while it runs makes another re-read owed. Observe
// reports whether it re-read.
func (r *NamespaceReread) Observe(backlog int) bool {
	if d := r.src.Dropped(AggregatorSubscriber); d != r.dropped {
		r.dropped = d
		if !r.owed {
			r.owed, r.since = true, r.now() // a dropped namespace event is not sent again: only a re-read is owed
		}
	}
	if !r.owed || (backlog > 0 && r.now().Before(r.since.Add(NamespaceRereadBound))) {
		return false
	}
	r.owed = false
	r.Sweep()
	return true
}

// Sweep applies to the read model every namespace the cache holds whose finding
// changed and withdraws the finding of a namespace the cache no longer holds,
// then publishes each cluster's changes; it returns the number of subjects
// published. A namespace whose finding is the one the read model shows is not
// applied and not published. Only a finding the read model shows can be
// compared: when the cluster's model has no check of judge from the evaluator, or
// a waiver or an exemption decides a namespace's result, the namespace is
// applied.
func (r *NamespaceReread) Sweep() int {
	published := 0
	for _, cl := range r.src.Clusters() {
		objs, _, err := r.src.List(cl, "namespace", nil)
		if err != nil {
			continue // the cluster watches no namespace
		}
		model, known := r.shownFindings(cl)
		var current, gone []Subject
		held := make(map[string]bool, len(objs))
		for _, o := range objs {
			held[o.GetName()] = true
			ev := k8scache.Event{Cluster: cl, Kind: "namespace", Type: k8scache.EventModified, Object: o, At: r.now()}
			if f, ok := model[o.GetName()]; known && sameFinding(r.judge.Apply(ev, nil), f, ok) {
				continue // the finding did not change
			}
			cur, lost := r.model.Apply(ev)
			current, gone = append(current, cur...), append(gone, lost...)
		}
		for _, s := range r.model.Current(cl) {
			if s.Key.Kind != "Namespace" || s.Key.Namespace != "" || held[s.Key.Name] {
				continue
			}
			o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": s.Key.Name}}}
			cur, lost := r.model.Apply(k8scache.Event{Cluster: cl, Kind: "namespace", Type: k8scache.EventDeleted, Object: o, At: r.now()})
			current, gone = append(current, cur...), append(gone, lost...)
		}
		if len(current)+len(gone) > 0 {
			r.publish(cl, ChangeKind("namespace"), current, gone)
			published += len(current) + len(gone)
		}
	}
	return published
}

// shownFindings returns the finding of the check the read model shows of each
// namespace of cluster cl that has one (a zero finding when a waiver or an
// exemption decided the result), and false when the cluster's model has no such
// check from the evaluator, so that nothing is shown to compare with.
func (r *NamespaceReread) shownFindings(cl string) (map[string]Finding, bool) {
	if !slices.ContainsFunc(r.model.Checks(cl), func(k Check) bool { return k.ID == r.check && k.Source == SourceEvaluator }) {
		return nil, false
	}
	out := map[string]Finding{}
	for _, v := range r.model.Subjects(cl) {
		if v.Subject.Key.Kind != "Namespace" || v.Subject.Key.Namespace != "" {
			continue
		}
		for _, res := range v.Results {
			if res.Check == r.check {
				out[v.Subject.Key.Name] = res.Finding
			}
		}
	}
	return out, true
}

// sameFinding reports whether want, the findings judge gives a namespace (at most
// one), is what the read model shows of it (got, or nothing when ok is false);
// the instant a finding was observed is not compared.
func sameFinding(want []Finding, got Finding, ok bool) bool {
	if len(want) == 0 {
		return !ok
	}
	w := want[0]
	w.ObservedAt = got.ObservedAt
	return reflect.DeepEqual(w, got) // a zero got, when ok is false, is never equal: the adapter names its check
}
