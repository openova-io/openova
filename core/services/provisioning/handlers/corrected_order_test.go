package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

// orderRecords holds the records of one order, newest last, and what was done.
type orderRecords struct {
	all []*store.Provision
	err error
	did []string
}

func (o *orderRecords) GetProvisionByTenant(context.Context, string) (*store.Provision, error) {
	if o.err != nil || len(o.all) == 0 {
		return nil, o.err
	}
	return o.all[len(o.all)-1], nil
}

func (o *orderRecords) ReapStaleInFlightProvision(_ context.Context, _ string, staleAfter time.Duration) (int, error) {
	if staleAfter == 0 {
		o.did = append(o.did, "end")
		for _, p := range o.all {
			if p.Status == "provisioning" {
				p.Status = "failed"
			}
		}
	}
	return 1, nil
}

func (o *orderRecords) start(_ context.Context, order store.Provision) (*store.Provision, error) {
	o.did = append(o.did, "start")
	order.Status = "provisioning"
	o.all = append(o.all, &order)
	return &order, nil
}

func (o *orderRecords) orders() *correctedOrders { return &correctedOrders{records: o, start: o.start} }

func firstAttempt(status string) *store.Provision {
	return &store.Provision{ID: "p-1", TenantID: "tenant-abc", OrderID: "o-1", PlanID: "m", Apps: []string{"wordpress"}, Subdomain: "acme", Status: status}
}

func TestCorrectedOrder_IsFollowedAgainWithItsApplications(t *testing.T) {
	first := firstAttempt("provisioning")
	r := &orderRecords{all: []*store.Provision{first}}
	started, err := r.orders().follow(context.Background(), "tenant-abc", "evt-1", false)
	if err != nil || !started {
		t.Fatalf("started %v, err %v", started, err)
	}
	if !slices.Equal(r.did, []string{"end", "start"}) {
		t.Fatalf("did %v, want the first record ended before the second starts", r.did)
	}
	got := r.all[1]
	if got.TenantID != "tenant-abc" || got.OrderID != "o-1" || got.PlanID != "m" || got.Subdomain != "acme" || !slices.Equal(got.Apps, first.Apps) {
		t.Errorf("the second record %+v is not the order of the first", got)
	}
	if started, err := r.orders().follow(context.Background(), "tenant-abc", "evt-1", false); started || err != nil || len(r.all) != 2 {
		t.Errorf("the same event started a record again: %v %v, %d records", started, err, len(r.all))
	}

	none := &orderRecords{}
	if started, err := none.orders().follow(context.Background(), "tenant-abc", "evt-1", false); started || err != nil || len(none.did) != 0 {
		t.Errorf("no first record: err %v, did %v; order.placed starts it", err, none.did)
	}
	down := &orderRecords{err: errors.New("store down")}
	if _, err := down.orders().follow(context.Background(), "tenant-abc", "evt-1", false); err == nil {
		t.Error("an unread record must send the event again")
	}
}

// What the storefront reads while catalyst-api works on the corrected order,
// and after its answer: never the first attempt's record, whose failure is
// history, and never one that hangs after a refusal.
func TestTenantCreated_ACorrectedOrderLeavesItsFirstAttemptBehindBeforeCatalystAPIIsAsked(t *testing.T) {
	for _, tc := range []struct {
		name      string
		corrected bool
		first     string
		status    int
		asked     string // the newest record's status when catalyst-api is asked
		after     string
		records   int
	}{
		{"the first attempt gave up", true, "failed", http.StatusCreated, "provisioning", "provisioning", 2},
		{"the first attempt still runs", true, "provisioning", http.StatusOK, "provisioning", "provisioning", 2},
		{"catalyst-api is not ready", true, "failed", http.StatusServiceUnavailable, "provisioning", "provisioning", 2},
		{"catalyst-api refuses", true, "failed", http.StatusBadRequest, "provisioning", "failed", 2},
		{"an order that was not corrected", false, "failed", http.StatusCreated, "failed", "failed", 1},
	} {
		h, api, _ := apiHarness(t, tc.status, `{"status":"committed"}`)
		r := &orderRecords{all: []*store.Provision{firstAttempt(tc.first)}}
		h.corrected = r.orders()
		newest := func() string { return r.all[len(r.all)-1].Status }
		asked := ""
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			asked = newest()
			if tc.corrected && r.all[0].Status != "failed" {
				t.Errorf("%s: the first record is still %s when catalyst-api is asked", tc.name, r.all[0].Status)
			}
			api.ServeHTTP(w, req)
		}))
		defer srv.Close()
		h.OrganizationAPI.URL = srv.URL

		p := orderPayload
		p.Corrected = tc.corrected
		err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, p))
		if (err != nil) != (tc.status == http.StatusServiceUnavailable) {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if asked != tc.asked || newest() != tc.after || len(r.all) != tc.records {
			t.Errorf("%s: %q when asked, %q after, %d records; want %q, %q, %d", tc.name, asked, newest(), len(r.all), tc.asked, tc.after, tc.records)
		}
	}
}

// catalyst-api may answer only at a later delivery, when the second progress
// has already used up its time.
func TestTenantCreated_ACorrectedOrderSentAgainGetsItsFullTimeOnceCommitted(t *testing.T) {
	h, api, _ := apiHarness(t, http.StatusServiceUnavailable, `{}`)
	r := &orderRecords{all: []*store.Provision{firstAttempt("failed")}}
	h.corrected = r.orders()
	p := orderPayload
	p.Corrected = true
	for range 3 {
		if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, p)); err == nil {
			t.Fatal("503 must send the event again")
		}
	}
	if len(r.all) != 2 {
		t.Fatalf("%d records after three deliveries without a commit, want 2", len(r.all))
	}
	r.all[1].Status = "failed" // it gave up
	api.status = http.StatusCreated
	if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, p)); err != nil {
		t.Fatal(err)
	}
	if len(r.all) != 3 || r.all[2].Status != "provisioning" || r.all[2].OrderID != "o-1" {
		t.Errorf("%d records, the newest %+v; want a running one", len(r.all), r.all[len(r.all)-1])
	}
}

// The workflow of the first attempt still runs when the owner corrects the
// address. Its record was ended, and its give-up must not reach the order,
// which is being installed again.
func TestMarkProvisionFailed_AnEndedRecordStaysAsItIs(t *testing.T) {
	for _, status := range []string{"failed", "completed"} {
		p := &store.Provision{Status: status, Steps: []store.ProvisionStep{{Status: "running"}}}
		if markProvisionFailed(p, 0, "not ready") {
			t.Errorf("a record that is %s was failed again", status)
		}
		if p.Status != status || p.Steps[0].Status != "running" {
			t.Errorf("a record that is %s was changed: %+v", status, p)
		}
	}
	p := &store.Provision{Status: "provisioning", Steps: []store.ProvisionStep{{Status: "running"}}}
	if !markProvisionFailed(p, 0, "not ready") || p.Status != "failed" {
		t.Errorf("a running record must fail: %+v", p)
	}
}
