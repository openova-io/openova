package recordoverlap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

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
