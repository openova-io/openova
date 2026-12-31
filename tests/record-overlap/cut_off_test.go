package recordoverlap

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// broker counts the announced launches.
type broker struct {
	mu      sync.Mutex
	created map[string]int
}

func (b *broker) Publish(_ context.Context, _ string, e *events.Event) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e.Type == "tenant.created" {
		b.created[e.TenantID]++
	}
	return nil
}

func (b *broker) Close() {}

// settle is billing offering the paid order to the service.
func settle(ctx context.Context, h *handlers.Handler, id string) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"order_id":"order-1"}`)).WithContext(ctx)
	r.SetPathValue("id", id)
	h.InternalLaunchTenant(httptest.NewRecorder(), r)
}

// Billing waits a few seconds for the answer and hangs up. Whatever the launch
// was doing then, it is written and announced, or not written and launched by
// the next offer.
func TestACallerThatHangsUpLeavesNoLaunchUnannounced(t *testing.T) {
	s := store.New(client, newDatabase(t))
	b := &broker{created: map[string]int{}}
	h := &handlers.Handler{Store: s, Producer: b}
	stranded, twice := 0, 0
	for round := range rounds {
		o := newOrganization(t, s, unpaid)
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(round*20)*time.Microsecond)
		settle(ctx, h, o.ID)
		cancel()
		settle(context.Background(), h, o.ID)
		switch status := read(t, s, o.ID).Status; {
		case status != launched || b.created[o.ID] == 0:
			stranded++
		case b.created[o.ID] > 1:
			twice++
		}
	}
	t.Logf("%d rounds: launched without a word in %d, announced twice in %d", rounds, stranded, twice)
	if stranded+twice > 0 {
		t.Errorf("of %d paid orders, %d were launched without tenant.created and %d announced twice; want each announced once",
			rounds, stranded, twice)
	}
}

// A caller who has gone when his change is about to be written does not take the
// write along: it would otherwise run on, with nobody who waits for it.
func TestAWriteOutlivesItsCaller(t *testing.T) {
	s := store.New(client, newDatabase(t))
	o := newOrganization(t, s, active)
	ctx, hangUp := context.WithCancel(t.Context())
	defer hangUp()
	_, err := s.UpdateTenant(ctx, o.ID, func(o *store.Tenant) error {
		hangUp()
		o.Name = replacedBy
		return nil
	})
	if name := read(t, s, o.ID).Name; err != nil || name != replacedBy {
		t.Errorf("the change ended with %v and left the name %q, want it written: %q", err, name, replacedBy)
	}
}

// A process that ended in the middle of a change leaves its claim behind. It
// holds others off while its write could still come, and no longer. How long that
// is, the waiting process measures itself: the time on the claim comes from
// another machine, whose clock may be behind or ahead.
func TestAClaimOfAnEndedProcess(t *testing.T) {
	db := newDatabase(t)
	s := store.New(client, db)
	claimed := func(id string, age time.Duration) {
		_, err := client.Database(db).Collection("tenant_changes").InsertOne(context.Background(),
			bson.D{{Key: "_id", Value: id + "|1"}, {Key: "tenant_id", Value: id}, {Key: "n", Value: int64(1)},
				{Key: "at", Value: time.Now().UTC().Add(-age)}})
		must(t, err)
	}
	for name, age := range map[string]time.Duration{"a clock behind": time.Minute, "a clock ahead": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := newOrganization(t, s, unpaid)
			claimed(o.ID, age)
			var won bool
			begun := time.Now()
			launch(t, s, o.ID, unpaid, "", &won)()
			if !won {
				t.Error("a claim nobody writes for any more stops the launch")
			}
			if took := time.Since(begun); took < 25*time.Second {
				t.Errorf("the claim was passed over after %s, while its write could still come", took)
			}
		})
	}
	t.Run("fresh", func(t *testing.T) {
		t.Parallel()
		o := newOrganization(t, s, unpaid)
		claimed(o.ID, 0)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		got, err := s.LaunchTenant(ctx, o.ID, unpaid, launched, "", store.Commerce{})
		if got != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("launch = %v, %v, want it to wait for the claim", got, err)
		}
		if status := read(t, s, o.ID).Status; status != unpaid {
			t.Errorf("status = %q, want %q", status, unpaid)
		}
	})
}
