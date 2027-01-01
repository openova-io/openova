package recordoverlap

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// givenUp is an order whose workflow ended before billing launched it.
func givenUp(t *testing.T, s *store.Store) *store.Tenant {
	t.Helper()
	o := newOrganization(t, s, unpaid)
	status, err := s.GiveUpLaunch(context.Background(), o.ID, "", "no answer in time",
		store.LaunchStatuses{Launched: launched, Unpaid: unpaid, Failed: failed})
	must(t, err)
	if o = read(t, s, o.ID); status != unpaid || !o.LaunchGivenUp {
		t.Fatalf("given up: %q, mark %v, want %q with the mark", status, o.LaunchGivenUp, unpaid)
	}
	return o
}

// press is the administrator setting the status in the back office.
func press(h *handlers.Handler, id, status string) int {
	ctx := middleware.WithClaims(context.Background(), jwt.MapClaims{"sub": "admin", "role": "superadmin"})
	r := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"status":"`+status+`"}`)).WithContext(ctx)
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	h.AdminUpdateStatus(w, r)
	return w.Code
}

// The order was given up, then launched, and is ready. It is an Organization
// like any other: nothing says any more that it was not launched, and a press on
// "Launch again" changes nothing.
func TestALaunchedOrderIsNeverLaunchedAgain(t *testing.T) {
	ctx := context.Background()
	s := store.New(client, newDatabase(t))
	b := &broker{created: map[string]int{}}
	h := &handlers.Handler{Store: s, Producer: b}
	o := givenUp(t, s)
	settle(ctx, h, o.ID)
	if o = read(t, s, o.ID); o.Status != launched || o.LaunchGivenUp {
		t.Errorf("after the launch: %q, given up %v, want %q without the mark", o.Status, o.LaunchGivenUp, launched)
	}
	done, err := s.EndLaunch(ctx, o.ID, launched, o.LaunchRun, active, "")
	must(t, err)
	if o = read(t, s, o.ID); !done || o.Status != active || o.LaunchGivenUp {
		t.Errorf("when it is ready: %v, %q, given up %v, want %q without the mark", done, o.Status, o.LaunchGivenUp, active)
	}
	if code := press(h, o.ID, launched); code != http.StatusConflict {
		t.Errorf("the press answers %d, want %d", code, http.StatusConflict)
	}
	if o = read(t, s, o.ID); o.Status != active || b.created[o.ID] != 1 {
		t.Errorf("after the press: %q, announced %d times, want %q, once", o.Status, b.created[o.ID], active)
	}
}

// A press launches an order only on billing's word that it is paid. Here billing
// is not reached, so nothing is launched and nothing changes.
func TestAPressLaunchesNoOrderWithoutBillingsWord(t *testing.T) {
	s := store.New(client, newDatabase(t))
	b := &broker{created: map[string]int{}}
	h := &handlers.Handler{Store: s, Producer: b}
	for name, o := range map[string]*store.Tenant{"given up": givenUp(t, s), "waiting": newOrganization(t, s, unpaid)} {
		for _, status := range []string{launched, active} {
			if code := press(h, o.ID, status); code < 400 {
				t.Errorf("%s: the press for %q answers %d, want a refusal", name, status, code)
			}
		}
		if got := read(t, s, o.ID); got.Status != unpaid || b.created[o.ID] != 0 {
			t.Errorf("%s: %q, announced %d times, want %q, never", name, got.Status, b.created[o.ID], unpaid)
		}
	}
}

// The plain way of setting a status starts no launch, from no status.
func TestSettingAStatusStartsNoLaunch(t *testing.T) {
	s := store.New(client, newDatabase(t))
	h := &handlers.Handler{Store: s, Producer: &broker{created: map[string]int{}}}
	for _, from := range []string{active, "suspended", "deleted"} {
		o := newOrganization(t, s, from)
		if code := press(h, o.ID, launched); code != http.StatusConflict {
			t.Errorf("%s: %d, want %d", from, code, http.StatusConflict)
		}
		if status := read(t, s, o.ID).Status; status != from {
			t.Errorf("%s became %q", from, status)
		}
	}
	// What the back office does set still works.
	o := newOrganization(t, s, active)
	if code := press(h, o.ID, "suspended"); code != http.StatusOK || read(t, s, o.ID).Status != "suspended" {
		t.Errorf("suspending: %d, %q", code, read(t, s, o.ID).Status)
	}
}

// Billing can still launch an order that was given up, and that launch has a
// mark of its own, because the workflow without one is gone.
func TestAGivenUpOrderStaysLaunchable(t *testing.T) {
	s := store.New(client, newDatabase(t))
	o := givenUp(t, s)
	var won bool
	launch(t, s, o.ID, unpaid, "", &won)()
	if o = read(t, s, o.ID); !won || o.Status != launched || o.LaunchRun == "" {
		t.Errorf("launched %v, status %q, mark %q, want a launch with a mark", won, o.Status, o.LaunchRun)
	}
}

// The launch and the note that it is not announced yet are one write: a process
// that ends right after it leaves a launch which the next offer announces.
func TestALaunchIsWrittenWithItsMissingAnnouncement(t *testing.T) {
	s := store.New(client, newDatabase(t))
	o := newOrganization(t, s, unpaid)
	var won bool
	before := time.Now().UTC().Truncate(time.Millisecond)
	launch(t, s, o.ID, unpaid, "", &won)()
	o = read(t, s, o.ID)
	if !won || o.AnnounceBy == nil {
		t.Fatalf("launched %v, to be announced by %v, want a launch with that time", won, o.AnnounceBy)
	}
	if wait := o.AnnounceBy.Sub(before); wait < store.AnnounceLimit || wait > store.AnnounceLimit+time.Minute {
		t.Errorf("to be announced within %v, want %v", wait, store.AnnounceLimit)
	}
}

// The workflow of a first launch gives up before the launch was announced: the
// launch goes on, and its announcement carries a mark, for a new workflow. The
// late note of the announcement before changes nothing.
func TestALaunchThatWasNeverAnnouncedGoesOnAfterItsWorkflowGaveUp(t *testing.T) {
	ctx := context.Background()
	s := store.New(client, newDatabase(t))
	var ahead time.Duration
	s.SetClock(func() time.Time { return time.Now().Add(ahead) })
	o := newOrganization(t, s, unpaid)
	_, err := s.LaunchTenant(ctx, o.ID, unpaid, launched, "", store.Commerce{})
	must(t, err)
	status, err := s.GiveUpLaunch(ctx, o.ID, "", "no answer in time",
		store.LaunchStatuses{Launched: launched, Unpaid: unpaid, Failed: failed})
	must(t, err)
	must(t, s.LaunchAnnounced(ctx, o.ID, ""))
	if o = read(t, s, o.ID); status != launched || o.Status != launched || o.AnnounceBy == nil || !o.LaunchGivenUp {
		t.Fatalf("given up: %q, status %q, due %v, mark %v, want a launch still to be announced", status, o.Status, o.AnnounceBy, o.LaunchGivenUp)
	}
	_, err = s.TakeOverAnnouncement(ctx, o.ID, launched, store.Commerce{})
	must(t, err)
	ahead = 48 * time.Hour
	taken, err := s.TakeOverAnnouncement(ctx, o.ID, launched, store.Commerce{})
	must(t, err)
	if taken == nil || taken.LaunchRun == "" {
		t.Fatalf("taken over: %+v, want a launch with a mark", taken)
	}
	must(t, s.LaunchAnnounced(ctx, o.ID, taken.LaunchRun))
	if o = read(t, s, o.ID); o.Status != launched || o.AnnounceBy != nil || o.LaunchGivenUp {
		t.Errorf("announced: %q, due %v, mark %v, want a launch that is announced", o.Status, o.AnnounceBy, o.LaunchGivenUp)
	}
}

// hangUp is a broker during whose work the caller goes away.
type hangUp struct {
	broker
	leave context.CancelFunc
}

func (b *hangUp) Publish(ctx context.Context, topic string, e *events.Event) error {
	b.leave()
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.broker.Publish(ctx, topic, e)
}

// The announcement does not end with the caller that started it.
func TestTheAnnouncementOutlivesItsCaller(t *testing.T) {
	s := store.New(client, newDatabase(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := &hangUp{broker: broker{created: map[string]int{}}, leave: cancel}
	o := newOrganization(t, s, unpaid)
	settle(ctx, &handlers.Handler{Store: s, Producer: b}, o.ID)
	o = read(t, s, o.ID)
	if o.Status != launched || b.created[o.ID] != 1 || o.AnnounceBy != nil {
		t.Errorf("status %q, announced %d times, still to be announced by %v, want %q, once and noted",
			o.Status, b.created[o.ID], o.AnnounceBy, launched)
	}
}

// noBroker is a broker that is not reached.
type noBroker struct{}

func (noBroker) Publish(context.Context, string, *events.Event) error { return errors.New("no broker") }
func (noBroker) Close()                                               {}

// The order was given up, then launched while the broker was away: the launch is
// taken back, and the next one still needs a mark, or it starts no workflow.
func TestALaunchThatIsTakenBackStaysGivenUp(t *testing.T) {
	s := store.New(client, newDatabase(t))
	o := givenUp(t, s)
	settle(context.Background(), &handlers.Handler{Store: s, Producer: noBroker{}}, o.ID)
	if o = read(t, s, o.ID); o.Status != unpaid || !o.LaunchGivenUp {
		t.Errorf("taken back: %q, given up %v, want %q with the mark", o.Status, o.LaunchGivenUp, unpaid)
	}
	b := &broker{created: map[string]int{}}
	settle(context.Background(), &handlers.Handler{Store: s, Producer: b}, o.ID)
	if o = read(t, s, o.ID); o.Status != launched || o.LaunchRun == "" || b.created[o.ID] != 1 {
		t.Errorf("launched: %q, mark %q, announced %d times, want %q with a mark, once", o.Status, o.LaunchRun, b.created[o.ID], launched)
	}
}

// The end of a launch removes that it was given up, also when the note that it
// is announced was lost.
func TestTheEndOfALaunchRemovesThatItWasGivenUp(t *testing.T) {
	ctx := context.Background()
	s := store.New(client, newDatabase(t))
	o := givenUp(t, s)
	l, err := s.LaunchTenant(ctx, o.ID, unpaid, launched, "", store.Commerce{})
	must(t, err)
	done, err := s.EndLaunch(ctx, o.ID, launched, l.LaunchRun, active, "")
	must(t, err)
	if o = read(t, s, o.ID); !done || o.Status != active || o.LaunchGivenUp {
		t.Errorf("ended %v: %q, given up %v, want %q without the mark", done, o.Status, o.LaunchGivenUp, active)
	}
}

// A launch that was written and not announced is announced with what was paid,
// also when the record was changed in between. Before its time nobody takes it
// over and nothing is written.
func TestAnAnnouncementIsTakenOverWithWhatWasPaid(t *testing.T) {
	ctx := context.Background()
	name := newDatabase(t)
	s := store.New(client, name)
	var ahead time.Duration
	s.SetClock(func() time.Time { return time.Now().Add(ahead) })
	o := newOrganization(t, s, unpaid)
	paid := store.Commerce{PlanID: "s", OrderID: "order-1", Cart: &store.Cart{Apps: []string{paidApp}}}
	_, err := s.LaunchTenant(ctx, o.ID, unpaid, launched, "", paid)
	must(t, err)
	set := func(fields bson.D) {
		_, err := client.Database(name).Collection("tenants").UpdateByID(ctx, o.ID, bson.D{{Key: "$set", Value: fields}})
		must(t, err)
	}
	set(bson.D{{Key: "plan_id", Value: "xl"}, {Key: "apps", Value: []string{paidApp, unpaidApp}}})
	paid.Cart = &store.Cart{}
	if l, err := s.TakeOverAnnouncement(ctx, o.ID, launched, paid); err != nil || l != nil {
		t.Fatalf("before its time: %v, %v, want nothing", l, err)
	}
	if o = read(t, s, o.ID); o.PlanID != "xl" {
		t.Errorf("before its time the plan became %q", o.PlanID)
	}
	// Another machine's clock says that it is overdue; that decides nothing.
	set(bson.D{{Key: "announce_by", Value: time.Now().Add(-time.Hour)}})
	if l, err := s.TakeOverAnnouncement(ctx, o.ID, launched, paid); err != nil || l != nil {
		t.Fatalf("by the other clock: %v, %v, want nothing", l, err)
	}
	ahead = store.AnnounceLimit
	l, err := s.TakeOverAnnouncement(ctx, o.ID, launched, paid)
	must(t, err)
	o = read(t, s, o.ID)
	for what, got := range map[string]*store.Tenant{"the caller": l, "the record": o} {
		if got == nil || got.PlanID != "s" || len(got.Apps) != 2 || got.AnnounceBy == nil || !got.AnnounceBy.After(time.Now()) {
			t.Errorf("%s has %+v, want plan s, both applications and a new time to announce", what, got)
		}
	}
}
