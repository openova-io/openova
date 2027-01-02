package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

const gaveUp = `{"error":"the Organization did not appear in time"}`

// launchBroker keeps the tenant.created events; meanwhile, when set, runs once
// while the broker takes the next one.
type launchBroker struct {
	mu        sync.Mutex
	runs      []string
	meanwhile func()
}

func (b *launchBroker) Publish(_ context.Context, _ string, e *events.Event) error {
	if e.Type != "tenant.created" {
		return nil
	}
	var sent struct {
		LaunchRun string `json:"launch_run"`
	}
	if err := json.Unmarshal(e.Data, &sent); err != nil {
		return err
	}
	b.mu.Lock()
	b.runs = append(b.runs, sent.LaunchRun)
	hook := b.meanwhile
	b.meanwhile = nil
	b.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}
func (*launchBroker) Close() {}

// paidAcme is the service over one Organization whose order waits for its
// launch. offer is billing's next offer of the order.
type paidAcme struct {
	t      *testing.T
	db     *fakeDatabase
	h      *Handler
	broker *launchBroker
}

func newPaidAcme(t *testing.T) *paidAcme {
	db := &fakeDatabase{}
	putWithMembers(t, db, acme(statusPendingPayment))
	h, _ := handlerOver(t, db, true)
	b := &launchBroker{}
	h.Producer = b
	return &paidAcme{t, db, h, b}
}

func (p *paidAcme) offer() {
	p.t.Helper()
	if code, answer := send(p.h.Routes(), http.MethodPost, "/tenant/internal/tenants/t-1/launch", `{"order_id":"o-1"}`); code != http.StatusOK {
		p.t.Fatalf("the offer answered %d %s", code, answer)
	}
}

func (p *paidAcme) hear(typ, data string) {
	p.t.Helper()
	if err := (&ConsumerHandler{Store: p.h.Store}).Start(p.t.Context(), feed{ended(typ, data)}); err != nil {
		p.t.Fatal(err)
	}
}

func (p *paidAcme) record() *store.Tenant {
	p.t.Helper()
	got, err := p.h.organizations().GetTenant(p.t.Context(), "t-1")
	if err != nil || got == nil {
		p.t.Fatalf("the record: %v, %v", got, err)
	}
	return got
}

// interrupt launches the order in a process that ends before it announces it.
func (p *paidAcme) interrupt() {
	p.t.Helper()
	died := errors.New("the process ended")
	launched := false
	_, _ = store.Launch(p.t.Context(), lostProcess{p.h.organizations().Launches()}, "t-1", statusPendingPayment, launchStatuses,
		store.Commerce{OrderID: "o-1"}, func(context.Context, *store.Tenant) error { launched = true; return died })
	if got := p.record(); !launched || got.Status != statusProvisioning || got.AnnounceBy == nil {
		p.t.Fatalf("status %q, due %v, want a launch that is not announced", got.Status, got.AnnounceBy)
	}
}

// lostProcess writes the launch and nothing after it.
type lostProcess struct{ store.LaunchWrites }

func (lostProcess) TakeBackLaunch(context.Context, *store.Tenant, string, string) (bool, error) {
	return false, errors.New("the process ended")
}

// A creation that was interrupted between its record and its event goes on, also
// after the workflow that waited for it gave up: the record says that the event
// never went out. It goes out once, and the workflow it starts is the one that is heard.
func TestAnInterruptedCreationGoesOnHoweverLongItTook(t *testing.T) {
	p := newPaidAcme(t)
	p.interrupt()
	for range 2 { // the broker may deliver the word twice
		p.hear("provision.failed", gaveUp)
	}
	if got := p.record(); got.Status != statusProvisioning || got.AnnounceBy == nil || !got.LaunchGivenUp || got.FailureReason != "" {
		t.Fatalf("status %q, due %v, given up %v, reason %q, want the creation still going on",
			got.Status, got.AnnounceBy, got.LaunchGivenUp, got.FailureReason)
	}
	p.offer() // finds it missing
	p.db.ahead.Store(int64(48 * time.Hour))
	for range 3 {
		p.offer()
	}
	got := p.record()
	if len(p.broker.runs) != 1 || got.LaunchRun == "" || p.broker.runs[0] != got.LaunchRun {
		t.Fatalf("tenant.created went out with %q and the record has %q, want one with the mark of the record", p.broker.runs, got.LaunchRun)
	}
	if got.Status != statusProvisioning || got.AnnounceBy != nil || got.LaunchGivenUp {
		t.Errorf("status %q, due %v, given up %v, want a launch that is announced", got.Status, got.AnnounceBy, got.LaunchGivenUp)
	}
	p.hear("provision.failed", gaveUp) // the workflow that is gone, a third time
	p.hear("provision.completed", `{"launch_run":"`+got.LaunchRun+`"}`)
	if got := p.record(); got.Status != statusActive {
		t.Errorf("status %q when the Organization is ready, want active", got.Status)
	}
}

// Without the word that the workflow gave up, the interrupted launch goes out
// as the first one, whose workflow still waits for it.
func TestAnInterruptedCreationKeepsAWorkflowThatWaits(t *testing.T) {
	p := newPaidAcme(t)
	p.interrupt()
	p.offer()
	p.db.ahead.Store(int64(48 * time.Hour))
	p.offer()
	p.offer()
	if got := p.record(); len(p.broker.runs) != 1 || p.broker.runs[0] != "" || got.LaunchRun != "" || got.AnnounceBy != nil {
		t.Errorf("announced with %q, the record has %q and due %v, want one without a mark", p.broker.runs, got.LaunchRun, got.AnnounceBy)
	}
}

// The workflow gives up while the announcement goes out: nobody waits for that
// announcement any more, so the record keeps it as missing and the next one
// carries a mark.
func TestTheWorkflowGivesUpDuringTheAnnouncement(t *testing.T) {
	p := newPaidAcme(t)
	p.broker.meanwhile = func() { p.hear("provision.failed", gaveUp) }
	p.offer()
	if got := p.record(); got.Status != statusProvisioning || got.AnnounceBy == nil || !got.LaunchGivenUp {
		t.Fatalf("status %q, due %v, given up %v, want the announcement still missing", got.Status, got.AnnounceBy, got.LaunchGivenUp)
	}
	p.offer()
	p.db.ahead.Store(int64(store.AnnounceLimit))
	p.offer()
	p.offer()
	if got := p.record(); len(p.broker.runs) != 2 || p.broker.runs[1] == "" || got.AnnounceBy != nil || got.LaunchRun != p.broker.runs[1] {
		t.Errorf("announced with %q, the record has %q and due %v, want a second one with a mark", p.broker.runs, got.LaunchRun, got.AnnounceBy)
	}
}

// A launch that was announced and then given up has failed, as before; so has a
// launch again, whose workflow starts with its announcement.
func TestAnAnnouncedCreationThatIsGivenUpHasFailed(t *testing.T) {
	p := newPaidAcme(t)
	p.offer()
	p.hear("provision.failed", gaveUp)
	if got := p.record(); got.Status != statusFailed || got.FailureReason == "" || got.LaunchGivenUp {
		t.Errorf("status %q, reason %q, given up %v, want failed with its reason", got.Status, got.FailureReason, got.LaunchGivenUp)
	}

	again := newPaidAcme(t)
	again.interrupt()
	again.db.set("tenants", "t-1", "launch_run", "1767000000000")
	again.hear("provision.failed", `{"error":"refused","launch_run":"1767000000000"}`)
	if got := again.record(); got.Status != statusFailed || got.AnnounceBy != nil {
		t.Errorf("status %q, due %v, want failed", got.Status, got.AnnounceBy)
	}
}
