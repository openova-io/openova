package recordoverlap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	provisions "github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// appChanges is an Organization whose owner installs and removes the app
// paidApp, with the broker in the middle of it.
type appChanges struct {
	t      *testing.T
	s      *store.Store
	dbName string
	org    string
	slug   string // of paidApp in the catalog
	h      *handlers.Handler
	mu     sync.Mutex
	sent   []*events.Event // what the services handed over
	onSend func()          // runs in the middle of a hand-over
}

func (a *appChanges) Publish(_ context.Context, _ string, e *events.Event) error {
	if a.onSend != nil {
		a.onSend()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, e)
	return nil
}

func (a *appChanges) Close() {}

func newAppChanges(t *testing.T) *appChanges {
	t.Helper()
	a := &appChanges{t: t, dbName: newDatabase(t), slug: "shop"}
	a.s = store.New(client, a.dbName)
	o := newOrganization(t, a.s, active)
	a.org = o.ID
	must(t, a.s.AddMember(t.Context(), &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
	apps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]catalog.App{{ID: paidApp, Slug: a.slug, Deployable: true}})
	}))
	t.Cleanup(apps.Close)
	a.h = &handlers.Handler{Store: a.s, Producer: a, Catalog: catalog.New(apps.URL)}
	return a
}

// ask sends the owner's request and answers what it was answered. The request
// runs as a server runs it: on a goroutine of its own, where a panic ends the
// request and nothing else.
func (a *appChanges) ask(handle http.HandlerFunc, body string) string {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.SetPathValue("id", a.org)
	r.SetPathValue("slug", a.slug)
	r = r.WithContext(middleware.WithClaims(a.t.Context(), owner))
	answer := httptest.NewRecorder()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		defer func() { _ = recover() }()
		handle(answer, r)
	}()
	<-ended
	return answer.Body.String()
}

func (a *appChanges) install() string   { return a.ask(a.h.InstallApp, `{"slug":"`+a.slug+`"}`) }
func (a *appChanges) uninstall() string { return a.ask(a.h.UninstallApp, "") }

// requested is the newest event of this type.
func (a *appChanges) requested(eventType string) *events.Event {
	a.t.Helper()
	for _, e := range slices.Backward(a.sent) {
		if e.Type == eventType {
			return e
		}
	}
	a.t.Fatalf("no event %s was handed over", eventType)
	return nil
}

// outcome is what provisioning says about the request.
func (a *appChanges) outcome(eventType string, request *events.Event) *events.Event {
	a.t.Helper()
	var asked map[string]any
	must(a.t, json.Unmarshal(request.Data, &asked))
	e, err := events.NewEvent(eventType, "provisioning", a.org, map[string]any{
		"app_id": paidApp, "app_slug": a.slug, "deploy_ids": []string{paidApp},
		"app_request": asked["app_request"],
	})
	must(a.t, err)
	return e
}

// oneByOne delivers the events in their order.
type oneByOne []*events.Event

func (d oneByOne) Subscribe(_ context.Context, handle func(*events.Event) error) error {
	for _, e := range d {
		if err := handle(e); err != nil {
			return err
		}
	}
	return nil
}

func (oneByOne) Close() {}

func (a *appChanges) deliver(es ...*events.Event) {
	a.t.Helper()
	must(a.t, (&handlers.ConsumerHandler{Store: a.s, Producer: a}).Start(a.t.Context(), oneByOne(es)))
}

func (a *appChanges) want(when string, onRecord bool, state string) {
	a.t.Helper()
	o := read(a.t, a.s, a.org)
	if has := slices.Contains(o.Apps, paidApp); has != onRecord || o.AppStates[paidApp] != state {
		a.t.Fatalf("%s: on the record %v with the mark %q, want %v with %q",
			when, has, o.AppStates[paidApp], onRecord, state)
	}
}

// undoTimePasses lets the time of the undo pass that the record holds for
// paidApp. false: it holds none.
func (a *appChanges) undoTimePasses() bool {
	a.t.Helper()
	undo := "app_undos." + paidApp + ".0"
	res, err := client.Database(a.dbName).Collection("tenants").UpdateOne(a.t.Context(),
		bson.D{{Key: "_id", Value: a.org}, {Key: undo, Value: bson.D{{Key: "$exists", Value: true}}}},
		bson.D{{Key: "$set", Value: bson.D{{Key: undo + ".until", Value: time.Now().Add(-time.Second)}}}})
	must(a.t, err)
	return res.MatchedCount == 1
}

// A request whose events were taken ends with its outcome and never by itself,
// however long it takes.
func TestATakenRequestStaysUntilItsOutcome(t *testing.T) {
	a := newAppChanges(t)
	a.install()
	a.undoTimePasses()
	a.want("long after the install was asked for", true, "installing")
	a.deliver(a.outcome("provision.app_ready", a.requested("tenant.app_install_requested")))
	a.uninstall()
	a.undoTimePasses()
	a.want("long after the removal was asked for", true, "uninstalling")
}

// The outcomes of an install and of the removal after it leave the same record
// in whatever order they come, and however often.
func TestALateOutcomeChangesNothing(t *testing.T) {
	for name, order := range map[string]func(ready, removed *events.Event) []*events.Event{
		"ready, removed":        func(a, b *events.Event) []*events.Event { return []*events.Event{a, b} },
		"removed, ready":        func(a, b *events.Event) []*events.Event { return []*events.Event{b, a} },
		"removed, ready, again": func(a, b *events.Event) []*events.Event { return []*events.Event{b, a, b, a} },
	} {
		t.Run(name, func(t *testing.T) {
			a := newAppChanges(t)
			a.install()
			ready := a.outcome("provision.app_ready", a.requested("tenant.app_install_requested"))
			a.deliver(ready)
			a.want("installed", true, "")
			a.uninstall()
			removed := a.outcome("provision.app_removed", a.requested("tenant.app_uninstall_requested"))
			a.deliver(ready)
			a.want("a late ready during the removal", true, "uninstalling")
			a.deliver(order(ready, removed)...)
			a.want("after both", false, "")
		})
	}
}

// An app of the order is installed by the launch, without a request of a
// person. Its late outcome does not bring the app back either.
func TestALateOutcomeOfTheLaunchChangesNothing(t *testing.T) {
	a := newAppChanges(t)
	o := &store.Tenant{Slug: "ordered", OwnerID: "owner", Status: "pending_payment", Subdomain: "ordered"}
	must(t, a.s.CreateTenant(t.Context(), o))
	must(t, a.s.AddMember(t.Context(), &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
	a.org = o.ID
	body := `{"order_id":"order-1","cart":{"apps":["` + paidApp + `"]}}`
	a.ask(a.h.InternalLaunchTenant, body)
	ready := a.outcome("provision.app_ready", a.requested("tenant.app_install_requested"))
	a.deliver(ready)
	a.want("launched", true, "")
	a.uninstall()
	a.deliver(a.outcome("provision.app_removed", a.requested("tenant.app_uninstall_requested")), ready)
	a.want("after a late ready of the launch", false, "")
}

// What is said about an earlier install or removal does not touch the app that
// was installed again since.
func TestALateOutcomeDoesNotTouchTheNextInstall(t *testing.T) {
	a := newAppChanges(t)
	a.install()
	first := a.requested("tenant.app_install_requested")
	a.deliver(a.outcome("provision.app_ready", first))
	a.uninstall()
	removed := a.outcome("provision.app_removed", a.requested("tenant.app_uninstall_requested"))
	a.deliver(removed)
	a.install()
	second := a.requested("tenant.app_install_requested")

	a.deliver(removed, a.outcome("provision.app_failed", first))
	a.want("late outcomes during the second install", true, "installing")
	a.deliver(a.outcome("provision.app_ready", second), removed)
	a.want("after the second install", true, "")
}

// An install that breaks off while it is handed over leaves no mark: the next
// one starts at once.
func TestAnInstallThatBreaksOffLeavesNoMark(t *testing.T) {
	a := newAppChanges(t)
	a.onSend = func() { panic("the hand-over breaks off") }
	a.install()
	a.want("after the broken-off install", false, "")
	a.onSend = nil
	if answer := a.install(); strings.Contains(answer, "already_installed") {
		t.Fatalf("the next install was answered %s", answer)
	}
	a.requested("tenant.app_install_requested")
	a.want("after the next install", true, "installing")
}

// A process that ends after it marked an install or a removal, before anybody
// took it, takes nothing back itself. Its request counts for as long as it could
// still be at work, and then ends by itself: for a reader and the next request.
func TestARequestWhoseProcessEndedEndsByItself(t *testing.T) {
	for name, c := range map[string]struct {
		again  func(*appChanges) string
		before bool // the app was installed before
		mark   string
	}{
		"install":   {(*appChanges).install, false, "installing"},
		"uninstall": {(*appChanges).uninstall, true, "uninstalling"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAppChanges(t)
			if c.before {
				a.install()
				a.deliver(a.outcome("provision.app_ready", a.requested("tenant.app_install_requested")))
			}
			_, err := a.s.UpdateTenant(t.Context(), a.org, func(o *store.Tenant) error {
				o.BeginAppRequest(c.mark, paidApp)
				return nil
			})
			must(t, err)
			a.want("while the request counts", true, c.mark)
			if !a.undoTimePasses() {
				t.Fatal("the record holds no undo of the request")
			}
			a.want("after its time", c.before, "")
			a.sent = nil
			c.again(a)
			if len(a.sent) != 1 {
				t.Fatalf("%d events handed over for the next request, want 1", len(a.sent))
			}
			a.want("after the next request", true, c.mark)
		})
	}
}

// The outcome of a request that nobody noted as taken counts, and stays when the
// time of the request has passed: before the outcome or after it, and also when
// provisioning does not name the request.
func TestTheOutcomeOfALostRequestStays(t *testing.T) {
	for name, c := range map[string]struct{ numbered, lateOutcome bool }{
		"with its number, after its time":     {true, true},
		"with its number, before its time":    {true, false},
		"without its number, after its time":  {false, true},
		"without its number, before its time": {false, false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAppChanges(t)
			var request int64
			_, err := a.s.UpdateTenant(t.Context(), a.org, func(o *store.Tenant) error {
				// Beside it another app waits, so the record's lists do not get empty.
				o.BeginAppRequest("installing", "another-app")
				o.Version++
				request = o.BeginAppRequest("installing", paidApp)
				o.Version--
				return nil
			})
			must(t, err)
			said := map[string]any{"app_id": paidApp}
			if c.numbered {
				said["app_request"] = request
			}
			ready, err := events.NewEvent("provision.app_ready", "provisioning", a.org, said)
			must(t, err)
			if c.lateOutcome {
				a.undoTimePasses()
			}
			a.deliver(ready)
			a.undoTimePasses()
			a.want("after the outcome", true, "")
		})
	}
}

// Only the Job of a committed change whose wait stands still is taken over, once
// and with what the wait needs.
func TestAnAbandonedJobIsTakenOverOnce(t *testing.T) {
	st := provisions.New(client, newDatabase(t))
	job := func(id, status, committed string, request int64) {
		must(t, st.CreateJob(t.Context(), &provisions.Job{
			ID: id, IdempotencyKey: id, Status: status, AppRequest: request, DeploySlugs: []string{"shop"},
			Steps: []provisions.JobStep{{Status: committed}, {Status: "running"}},
		}))
	}
	job("abandoned", "running", "completed", 7)
	job("ended", "succeeded", "completed", 7)
	job("not committed", "running", "pending", 7)
	job("without a number", "running", "completed", 0)
	created := time.Now()

	if j, err := st.TakeAbandonedJob(t.Context(), created.Add(-time.Minute)); err != nil || j != nil {
		t.Fatalf("took %v (%v) while every wait moves, want none", j, err)
	}
	time.Sleep(5 * time.Millisecond) // the database keeps milliseconds
	j, err := st.TakeAbandonedJob(t.Context(), created.Add(2*time.Millisecond))
	must(t, err)
	if j == nil || j.ID != "abandoned" || j.AppRequest != 7 || !slices.Equal(j.DeploySlugs, []string{"shop"}) {
		t.Fatalf("took %+v, want the abandoned Job with its request", j)
	}
	if j, err := st.TakeAbandonedJob(t.Context(), created.Add(2*time.Millisecond)); err != nil || j != nil {
		t.Fatalf("took %v (%v) a second time, want none", j, err)
	}
}
