package k8scache

import (
	"testing"
	"time"
)

// Dropped counts, per subscriber user, the events the fanout pushed out of a
// full buffer: a producer that sends only what changed must learn that its
// consumer lost some (the compliance evaluator engine, PR 9444).
func TestFanoutCountsDroppedEventsByUser(t *testing.T) {
	f, err := NewFactory(Config{Logger: quietLogger(), EventBufferSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	slow, unsubSlow := f.Subscribe("system:slow", nil)
	defer unsubSlow()
	fast, unsubFast := f.Subscribe("system:fast", nil)
	defer unsubFast()
	for i := range 5 {
		f.Publish(Event{Cluster: "acme", Kind: "pod", Type: EventAdded, Object: newPod("ns", "p"+itoa(i)), At: time.Now()})
		<-fast // the fast consumer keeps up
	}
	if got := f.Dropped("system:slow"); got != 3 {
		t.Fatalf("5 events into a buffer of 2 that is never read: Dropped = %d, want 3", got)
	}
	if got := f.Dropped("system:fast"); got != 0 {
		t.Fatalf("a consumer that keeps up: Dropped = %d, want 0", got)
	}
	if got := f.Dropped("nobody"); got != 0 {
		t.Fatalf("a user with no subscription: Dropped = %d, want 0", got)
	}
	if len(slow) != 2 {
		t.Fatalf("the slow buffer holds %d events, want 2 (the newest)", len(slow))
	}
}
