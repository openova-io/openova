package handlers

// outbox_earlier_test.go: while the service is replaced, an earlier version
// writes waiting rows without a mark beside this process.

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/events"
)

type countedMarks struct {
	outboxStore
	n atomic.Int64
}

func (c *countedMarks) MarkWaiting(ctx context.Context) error {
	c.n.Add(1)
	return c.outboxStore.MarkWaiting(ctx)
}

// besideEarlier is a process whose broker refuses, and a function that leaves an
// event of org-a as the earlier version does.
func besideEarlier(t *testing.T) (h *Handler, b *broker, leave func(ctx context.Context) error) {
	t.Helper()
	s, db := documentStore(t)
	b = &broker{refuse: all}
	h = &Handler{Store: s, Jobs: s, Provisions: s, Outbox: &countedMarks{outboxStore: s}, Producer: b}
	return h, b, func(ctx context.Context) error {
		if err := h.publishEvent(ctx, "provision.app_ready", "org-a", map[string]string{}); err != nil {
			return err
		}
		_, err := db.Collection("outgoing_events").UpdateMany(ctx, bson.D{}, bson.D{{Key: "$unset", Value: bson.D{{Key: "mark", Value: ""}}}})
		return err
	}
}

func TestEarlier_ItsEventLeavesBeforeALaterOne(t *testing.T) {
	h, b, leave := besideEarlier(t)
	ctx := context.Background()
	if err := leave(ctx); err != nil {
		t.Fatal(err)
	}
	b.set(nil)
	if err := h.publishEvent(ctx, "provision.app_removed", "org-a", map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if got := b.types(); !slices.Equal(got, []string{"provision.app_ready", "provision.app_removed"}) {
		t.Errorf("sent %v, want the event of the earlier version first", got)
	}
}

func TestEarlier_ItsEventIsFoundByALook(t *testing.T) {
	h, b, leave := besideEarlier(t)
	if err := leave(context.Background()); err != nil {
		t.Fatal(err)
	}
	b.set(nil)
	h.sendWaiting(context.Background())
	if got := b.types(); !slices.Equal(got, []string{"provision.app_ready"}) {
		t.Errorf("sent %v, want the event of the earlier version", got)
	}
}

// The received event comes again until the answer of the earlier version left.
func TestEarlier_AnUnsentAnswerKeepsItsCause(t *testing.T) {
	h, _, leave := besideEarlier(t)
	err := h.consume(context.Background(), &events.Event{ID: "cause", TenantID: "org-a"},
		func(ctx context.Context, _ *events.Event) error { return leave(ctx) })
	if err == nil {
		t.Error("the received event is acknowledged while its answer waits")
	}
}

// The search for such rows reads the whole outbox. It ends when the earlier
// version is gone.
func TestEarlier_TheSearchEnds(t *testing.T) {
	h, b, _ := besideEarlier(t)
	b.set(nil)
	ctx, marks := context.Background(), h.Outbox.(*countedMarks)
	send := func() int64 {
		before := marks.n.Load()
		if err := h.publishEvent(ctx, "provision.app_ready", "org-a", map[string]string{}); err != nil {
			t.Fatal(err)
		}
		return marks.n.Load() - before
	}
	if send() == 0 {
		t.Error("a new process does not look for the rows of an earlier version")
	}
	if _, _, err := h.forgetFinished(ctx, time.Now().Add(-keepFinished)); err != nil {
		t.Fatal(err)
	}
	if n := send(); n != 0 {
		t.Errorf("%d searches after the earlier version is gone, want none", n)
	}
}
