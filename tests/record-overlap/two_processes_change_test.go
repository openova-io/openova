package recordoverlap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// request is one change of the Organization id as its caller sends it.
type request struct {
	body   string
	claims map[string]any
	handle func(*handlers.Handler) http.HandlerFunc
}

var (
	owner      = map[string]any{"sub": "owner"}
	superadmin = map[string]any{"sub": "admin", "role": "superadmin"}

	edit = request{`{"name":"` + replacedBy + `"}`, owner,
		func(h *handlers.Handler) http.HandlerFunc { return h.UpdateOrg }}
)

func (q request) send(ctx context.Context, h *handlers.Handler, id string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(q.body))
	r.SetPathValue("id", id)
	answer := httptest.NewRecorder()
	q.handle(h)(answer, r.WithContext(middleware.WithClaims(ctx, q.claims)))
	return answer
}

// The payment settles in one process while another process, which has its own
// locks, changes the same Organization. Both changes were answered with
// success, so the record holds both, whichever came first. A status set before
// the launch is refused, and then the record holds the launch alone.
func TestAChangeInAnotherProcessAndTheLaunchBothStay(t *testing.T) {
	for name, c := range map[string]struct {
		request
		status, name string
	}{
		"edit": {edit, launched, replacedBy},
		"delete": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.DeleteOrg }}, "deleted", ""},
		"admin delete": {request{"", superadmin,
			func(h *handlers.Handler) http.HandlerFunc { return h.AdminDeleteTenant }}, "deleted", ""},
		"admin status": {request{`{"status":"suspended"}`, superadmin,
			func(h *handlers.Handler) http.HandlerFunc { return h.AdminUpdateStatus }}, "suspended", ""},
	} {
		t.Run(name, func(t *testing.T) {
			one, other := twoProcesses(t)
			h := &handlers.Handler{Store: other, Producer: &broker{created: map[string]int{}}}
			ctx := context.Background()
			undone, lost, refused := 0, 0, 0
			for range rounds {
				o := newOrganization(t, one, unpaid)
				must(t, one.AddMember(ctx, &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
				var won bool
				var answer *httptest.ResponseRecorder
				atOnce(launch(t, one, o.ID, unpaid, "", &won), func() { answer = c.send(ctx, h, o.ID) })
				status := c.status
				if name == "admin status" && answer.Code == http.StatusConflict &&
					strings.Contains(answer.Body.String(), "not launched yet") {
					refused++
					status = launched
				} else if answer.Code != http.StatusOK {
					t.Fatalf("the change was answered %d: %s", answer.Code, answer.Body)
				}
				got := read(t, one, o.ID)
				if got.Status != status || got.Name != c.name {
					lost++
				}
				if won && (len(got.Apps) != 1 || got.Apps[0] != paidApp) {
					undone++
				}
			}
			t.Logf("%d rounds: the launch was undone in %d, the change was lost in %d, refused before the launch in %d",
				rounds, undone, lost, refused)
			if undone+lost > 0 {
				t.Errorf("of %d rounds, the launch was undone in %d and the change lost in %d", rounds, undone, lost)
			}
		})
	}
}

// Two administrators delete one Organization, each through another process: one
// of them deletes it, the other is told that it is deleted already.
func TestTwoProcessesDeleteOnce(t *testing.T) {
	one, other := twoProcesses(t)
	h := &handlers.Handler{Store: one, Producer: &broker{created: map[string]int{}}}
	g := &handlers.Handler{Store: other, Producer: &broker{created: map[string]int{}}}
	remove := request{"", superadmin, func(h *handlers.Handler) http.HandlerFunc { return h.AdminDeleteTenant }}
	twice := 0
	for range rounds {
		o := newOrganization(t, one, active)
		var a, b int
		atOnce(func() { a = remove.send(context.Background(), h, o.ID).Code },
			func() { b = remove.send(context.Background(), g, o.ID).Code })
		if a+b != http.StatusOK+http.StatusNotFound {
			twice++
		}
	}
	t.Logf("%d rounds: not deleted exactly once in %d", rounds, twice)
	if twice > 0 {
		t.Errorf("of %d rounds, the Organization was not deleted exactly once in %d", rounds, twice)
	}
}

func TestTwoApplicationChangesInTwoProcessesBothStay(t *testing.T) {
	one, other := twoProcesses(t)
	ctx := context.Background()
	lost := 0
	for range rounds {
		o := newOrganization(t, one, active)
		atOnce(func() {
			if err := one.AtomicAppendApps(ctx, o.ID, []string{"second"}, map[string]string{"second": "installing"}); err != nil {
				t.Error(err)
			}
		}, func() {
			if err := other.SetAppState(ctx, o.ID, unpaidApp, "installed"); err != nil {
				t.Error(err)
			}
		})
		got := read(t, one, o.ID)
		if len(got.Apps) != 2 || got.AppStates["second"] != "installing" || got.AppStates[unpaidApp] != "installed" {
			lost++
		}
	}
	t.Logf("%d rounds: one of the two changes was lost in %d", rounds, lost)
	if lost > 0 {
		t.Errorf("of %d rounds, one of the two changes was lost in %d", rounds, lost)
	}
}

// The caller of an edit hangs up while its write runs, and the payment settles
// right after. The write is still under way in the database then: it must not
// arrive after the launch and take it back. Sixteen Organizations are busy at
// once, so that a write takes long enough to be cut off. Half of the callers hang
// up a moment after their write started, the others at any time of the edit.
//
// On a loaded machine the database can stand longer than the store waits for it.
// A launch that then returns an error is unknown, neither won nor lost, and its
// round is not judged; it is counted, and most rounds have to be judged.
func TestAnEditWhoseCallerHangsUpNeverUndoesTheLaunch(t *testing.T) {
	const busy = 16
	s := store.New(client, newDatabase(t))
	h := &handlers.Handler{Store: s, Producer: &broker{created: map[string]int{}}}
	ids := make([][]string, busy)
	var cut, unknown atomic.Int64
	stood := func(what string, err error) {
		unknown.Add(1)
		t.Logf("not judged, %s: %v", what, err)
	}
	var all sync.WaitGroup
	for lane := range busy {
		all.Go(func() {
			for round := range rounds {
				o := &store.Tenant{Slug: "example", OwnerID: "owner", Status: unpaid, Apps: []string{unpaidApp}}
				if err := s.CreateTenant(context.Background(), o); err != nil {
					stood("no Organization", err)
					continue
				}
				if err := s.AddMember(context.Background(), &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}); err != nil {
					stood("no owner", err)
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(round*200)*time.Microsecond)
				if round%2 == 1 {
					cancel()
					ctx, cancel = context.WithCancel(context.Background())
					ctx = context.WithValue(ctx, onUpdate{}, func() {
						time.AfterFunc(time.Duration(round*10)*time.Microsecond, cancel)
					})
				}
				if edit.send(ctx, h, o.ID).Code != http.StatusOK {
					cut.Add(1)
				}
				cancel()
				won, err := s.LaunchTenant(context.Background(), o.ID, unpaid, launched, "",
					store.Commerce{OrderID: "order-1", Cart: &store.Cart{Apps: []string{paidApp}}})
				switch {
				case err != nil:
					stood("the launch returned an error", err)
				case won == nil:
					t.Error("the launch did not win although nothing else starts one")
				default:
					ids[lane] = append(ids[lane], o.ID)
				}
			}
		})
	}
	all.Wait()
	undone, judged := 0, 0
	for _, lane := range ids {
		for _, id := range lane {
			o, err := s.GetTenant(context.Background(), id)
			for range 5 { // a read that failed says nothing and is repeated
				if err == nil {
					break
				}
				o, err = s.GetTenant(context.Background(), id)
			}
			must(t, err)
			judged++
			if o == nil || o.Status != launched || len(o.Apps) != 1 || o.Apps[0] != paidApp {
				undone++
			}
		}
	}
	t.Logf("%d rounds, %d edits cut off, %d rounds not judged: a won launch was undone in %d of %d",
		busy*rounds, cut.Load(), unknown.Load(), undone, judged)
	if undone > 0 {
		t.Errorf("of %d won launches, %d were undone by an edit whose caller had hung up", judged, undone)
	}
	if judged < busy*rounds*3/4 {
		t.Errorf("only %d of %d rounds could be judged: the database answers too slowly for this test", judged, busy*rounds)
	}
}
