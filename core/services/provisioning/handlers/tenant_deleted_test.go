// tenant_deleted_test.go — CTL-207: deleting a tenant removes what it owns.
// The Organization is deleted through catalyst-api's internal route, the path
// that owns it, and provision.tenant_removed (on which the tenant service
// hard-deletes the record) is emitted only after that route answered done. A
// failing step keeps the record and the event comes again (rule of a day-2
// change: transient answers within Day2GiveUpAfter); a refused one is reported
// failed, with a sentence for the customer. The Organization controller's
// event is a report, not an order: it cancels waits and nothing else.

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

func tenantDeletedEvent(t *testing.T, at time.Time) *events.Event {
	t.Helper()
	e, err := events.NewEvent("tenant.deleted", "tenant-service", "org-a", tenantDeletedData{ID: "org-a", Slug: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	e.Timestamp = at
	return e
}

func removedEvents(p *recordingPublisher) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, e := range p.captured {
		if e.Type == "provision.tenant_removed" {
			n++
		}
	}
	return n
}

// failedDeletion is the payload of provision.tenant_failed for a deletion.
type failedDeletion struct {
	TenantID string `json:"tenant_id"`
	Slug     string `json:"slug"`
	Action   string `json:"action"`
	Error    string `json:"error"`
}

func failedDeletions(t *testing.T, p *recordingPublisher) []failedDeletion {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []failedDeletion
	for _, e := range p.captured {
		if e.Type != "provision.tenant_failed" {
			continue
		}
		var f failedDeletion
		if err := json.Unmarshal(e.Data, &f); err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

// TestTenantDeleted_TheControllersReportCancelsTheWaits — the event of a
// deletion the control plane has done cancels the waits of that Organization's
// own record at once, orders nothing and reports nothing; the waits of another
// record under the same slug stay, and a report without an id ends none: it
// cannot say whose they are.
func TestTenantDeleted_TheControllersReportCancelsTheWaits(t *testing.T) {
	for _, c := range []struct {
		name     string
		tenantID string
		canceled bool
	}{
		{"the record's own Organization", "org-a", true},
		{"an Organization of another record", "org-b", false},
		{"an Organization without the label", "", false},
	} {
		a, api := sequenceClient(t, answer{http.StatusConflict, `{"error":"not-the-organization"}`})
		pub := &recordingPublisher{}
		h := &Handler{OrganizationAPI: a, Producer: pub}
		ctx, cancel := h.day2Cancels.Register(context.Background(), "acme", "org-a", "job-1")
		report, err := events.NewEvent("tenant.deleted", "organization-controller", "acme",
			tenantDeletedData{ID: "acme", Slug: "acme", TenantID: c.tenantID})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.handleTenantDeleted(context.Background(), report); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := ctx.Err() != nil; got != c.canceled {
			t.Errorf("%s: wait canceled %v, want %v", c.name, got, c.canceled)
		}
		if n := len(api.calls()); n != 0 || len(pub.captured) != 0 {
			t.Errorf("%s: %d calls of catalyst-api and %d events, want none", c.name, n, len(pub.captured))
		}
		cancel()
	}
}

// TestTenantDeleted_ASimilarNameKeepsItsWaits — an Organization deleted in the
// console ends its own wait alone: the one of a similar name goes on, and so does
// the one of a new Organization that has the name when the report comes again.
func TestTenantDeleted_ASimilarNameKeepsItsWaits(t *testing.T) {
	h := &Handler{}
	wait := func(slug, tenantID, job string) context.Context {
		ctx, cancel := h.day2Cancels.Register(context.Background(), slug, tenantID, job)
		t.Cleanup(cancel)
		return ctx
	}
	own, similar := wait("acme", "org-a", "job-1"), wait("acme-2", "org-a2", "job-2")
	report, err := events.NewEvent("tenant.deleted", organizationController, "acme",
		tenantDeletedData{ID: "acme", Slug: "acme", TenantID: "org-a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.handleTenantDeleted(context.Background(), report); err != nil {
		t.Fatal(err)
	}
	next := wait("acme", "org-new", "job-3")
	if err := h.handleTenantDeleted(context.Background(), report); err != nil {
		t.Fatal(err)
	}
	if own.Err() == nil || similar.Err() != nil || next.Err() != nil {
		t.Errorf("ended: own %v, similar name %v, next of the name %v; want the own alone", own.Err(), similar.Err(), next.Err())
	}
}

// TestTenantDeleted_RemovedOnlyAfterTheOrganizationIsDeleted — catalyst-api
// removing it still (503), then done (200): the first delivery is not acknowledged and
// reports nothing; the redelivery deletes the Organization once and only then
// reports the tenant removed.
func TestTenantDeleted_RemovedOnlyAfterTheOrganizationIsDeleted(t *testing.T) {
	a, api := sequenceClient(t, answer{http.StatusServiceUnavailable, `{"error":"organization-removing"}`}, answer{http.StatusOK, `{"status":"removed"}`})
	pub := &recordingPublisher{}
	h := &Handler{OrganizationAPI: a, Outbox: &memOutbox{}, Producer: pub, Provisions: &memProvisions{}}
	ev := tenantDeletedEvent(t, time.Now())
	if err := h.handleTenantDeleted(context.Background(), ev); err == nil {
		t.Fatal("catalyst-api answered 503: handled, want an error so the event comes again")
	}
	if n := removedEvents(pub); n != 0 {
		t.Fatalf("catalyst-api answered 503: %d tenant_removed, want none (the record stays)", n)
	}
	if err := h.handleTenantDeleted(context.Background(), ev); err != nil {
		t.Fatalf("catalyst-api answered 200: %v", err)
	}
	if n := removedEvents(pub); n != 1 {
		t.Fatalf("after the deletion: %d tenant_removed, want 1", n)
	}
	calls := api.calls()
	if len(calls) != 2 || calls[1].method != http.MethodDelete || calls[1].path != "/api/v1/internal/organizations/acme?tenant=org-a" {
		t.Fatalf("calls %v, want two DELETEs of /api/v1/internal/organizations/acme for the tenant deleted", calls)
	}
}

// TestTenantDeleted_RefusedLeavesTheWaitsAlone — a deletion catalyst-api
// refuses cancels no day-2 wait registered under that slug and reports nothing
// removed; a deletion that is done cancels them.
func TestTenantDeleted_RefusedLeavesTheWaitsAlone(t *testing.T) {
	for _, c := range []struct {
		answer   answer
		canceled bool
	}{
		{answer{http.StatusConflict, `{"error":"not-the-organization"}`}, false},
		{answer{http.StatusOK, `{"status":"removed"}`}, true},
	} {
		a, _ := sequenceClient(t, c.answer)
		pub := &recordingPublisher{}
		h := &Handler{OrganizationAPI: a, Outbox: &memOutbox{}, Producer: pub, Provisions: &memProvisions{}}
		ctx, cancel := h.day2Cancels.Register(context.Background(), "acme", "org-a", "job-1")
		if err := h.handleTenantDeleted(context.Background(), tenantDeletedEvent(t, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := ctx.Err() != nil; got != c.canceled || (removedEvents(pub) == 1) != c.canceled {
			t.Errorf("catalyst-api answered %d: canceled %v, %d tenant_removed; want canceled %v", c.answer.status, got, removedEvents(pub), c.canceled)
		}
		cancel()
	}
}

// TestTenantDeleted_FailingStepKeepsTheRecord — a final refusal, an old
// catalyst-api past the bound, and catalyst-api not configured report nothing
// removed; an Organization already absent (200) is removed, and so is a record
// whose name another record's Organization holds: nothing of it stands. What is
// not removed for good is reported failed once, in a sentence for the customer
// that holds nothing of the answer, and counted.
func TestTenantDeleted_FailingStepKeepsTheRecord(t *testing.T) {
	wantFailed := failedDeletion{
		TenantID: "org-a", Slug: "acme", Action: "delete",
		Error: "This Organization could not be deleted and is still running. Contact the administrator.",
	}
	for _, c := range []struct {
		name    string
		answer  answer
		at      time.Time
		wantErr bool
		removed int
	}{
		{"refused", answer{http.StatusConflict, `{"error":"organization-busy"}`}, time.Now(), false, 0},
		{"another record made the Organization of the name", answer{http.StatusConflict, `{"error":"organization-of-another-record"}`}, time.Now(), false, 1},
		{"old catalyst-api within the bound", answer{http.StatusNotFound, "404 page not found"}, time.Now(), true, 0},
		{"old catalyst-api past the bound", answer{http.StatusNotFound, "404 page not found"}, time.Now().Add(-Day2GiveUpAfter - time.Minute), false, 0},
		{"already absent", answer{http.StatusOK, `{"status":"absent"}`}, time.Now(), false, 1},
	} {
		a, _ := sequenceClient(t, c.answer)
		pub := &recordingPublisher{}
		h := &Handler{OrganizationAPI: a, Outbox: &memOutbox{}, Producer: pub, Provisions: &memProvisions{}}
		err := h.handleTenantDeleted(context.Background(), tenantDeletedEvent(t, c.at))
		if (err != nil) != c.wantErr {
			t.Errorf("%s: error %v, want an error %v", c.name, err, c.wantErr)
		}
		if n := removedEvents(pub); n != c.removed {
			t.Errorf("%s: %d tenant_removed, want %d", c.name, n, c.removed)
		}
		failed, counted := 0, uint64(0)
		if !c.wantErr && c.removed == 0 {
			failed, counted = 1, 1
		}
		if got := failedDeletions(t, pub); len(got) != failed || h.FailedDeletionCount() != counted {
			t.Errorf("%s: failed deletions reported %v and counted %d, want %d", c.name, got, h.FailedDeletionCount(), failed)
		} else if failed == 1 && got[0] != wantFailed {
			t.Errorf("%s: reported %+v, want %+v", c.name, got[0], wantFailed)
		}
	}
	pub := &recordingPublisher{}
	if err := (&Handler{Outbox: &memOutbox{}, Producer: pub, Provisions: &memProvisions{}}).handleTenantDeleted(context.Background(), tenantDeletedEvent(t, time.Now())); err == nil || removedEvents(pub) != 0 {
		t.Errorf("no catalyst-api client: error %v and %d tenant_removed, want an error and none", err, removedEvents(pub))
	}
}

// noRead is a store of provision records that cannot be read.
type noRead struct{ *memProvisions }

func (noRead) ListProvisionsByTenant(context.Context, string) ([]store.Provision, error) {
	return nil, errors.New("no database")
}

// The removal of an Organization names it by its own record: an id and a slug
// that are not one Organization remove nothing, and nothing is reported.
func TestTenantDeleted_TheIDAndTheSlugAreOneOrganization(t *testing.T) {
	launches := func(rows ...store.Provision) *memProvisions { return &memProvisions{rows: rows} }
	for _, c := range []struct {
		name     string
		launches provisionStore
		wantErr  bool
		removed  int
	}{
		{"launched with this slug", launches(store.Provision{TenantID: "org-a", Subdomain: "acme"}), false, 1},
		{"launched again with this slug", launches(store.Provision{TenantID: "org-a", Subdomain: "another"}, store.Provision{TenantID: "org-a", Subdomain: "acme"}), false, 1},
		{"launched with another slug", launches(store.Provision{TenantID: "org-a", Subdomain: "another"}), false, 0},
		{"no launch of this id", launches(store.Provision{TenantID: "org-b", Subdomain: "another"}), false, 1},
		{"the launches cannot be read", noRead{launches()}, true, 0},
	} {
		a, api := sequenceClient(t, answer{http.StatusAccepted, `{}`})
		pub := &recordingPublisher{}
		h := &Handler{OrganizationAPI: a, Outbox: &memOutbox{}, Producer: pub, Provisions: c.launches}
		if err := h.handleTenantDeleted(context.Background(), tenantDeletedEvent(t, time.Now())); (err != nil) != c.wantErr {
			t.Errorf("%s: error %v, want an error %v", c.name, err, c.wantErr)
		}
		if n := removedEvents(pub); n != c.removed || len(api.calls()) != c.removed {
			t.Errorf("%s: %d tenant_removed and %d calls to catalyst-api, want %d of each", c.name, n, len(api.calls()), c.removed)
		}
	}
}

// The Organization controller announces the same deletion with the slug as the
// id, on every pass of it. That event asks catalyst-api for nothing, leaves the
// running day-2 waits of an Organization of the name alone and reports nothing.
func TestTenantDeleted_TheControllersEventRemovesNothing(t *testing.T) {
	a, api := sequenceClient(t, answer{http.StatusAccepted, `{}`})
	pub := &recordingPublisher{}
	h := &Handler{OrganizationAPI: a, Outbox: &memOutbox{}, Producer: pub, Provisions: &memProvisions{}}
	wait, cancel := h.day2Cancels.Register(context.Background(), "acme", "org-a", "job-1")
	defer cancel()
	ev, err := events.NewEvent("tenant.deleted", "organization-controller", "acme", tenantDeletedData{ID: "acme", Slug: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := h.handleTenantDeleted(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(api.calls()); n != 0 || wait.Err() != nil || removedEvents(pub) != 0 {
		t.Fatalf("%d calls to catalyst-api, day-2 wait %v, %d tenant_removed; want nothing touched", n, wait.Err(), removedEvents(pub))
	}
}
