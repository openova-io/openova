package handlers

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

// oneRecord holds the progress of one order and what was asked of it, in order.
type oneRecord struct {
	first *store.Provision
	err   error
	did   []string
	got   store.Provision
}

func (o *oneRecord) GetProvisionByTenant(context.Context, string) (*store.Provision, error) {
	return o.first, o.err
}

func (o *oneRecord) ReapStaleInFlightProvision(_ context.Context, _ string, staleAfter time.Duration) (int, error) {
	if staleAfter == 0 {
		o.did = append(o.did, "end")
	}
	return 1, nil
}

func (o *oneRecord) start(_ context.Context, tenantID, orderID, planID string, apps []string, subdomain string) (*store.Provision, error) {
	o.did = append(o.did, "start")
	o.got = store.Provision{TenantID: tenantID, OrderID: orderID, PlanID: planID, Apps: apps, Subdomain: subdomain}
	return &o.got, nil
}

func TestCorrectedOrder_IsFollowedAgainWithItsApplications(t *testing.T) {
	first := &store.Provision{ID: "p-1", TenantID: "t-1", OrderID: "o-1", PlanID: "m", Apps: []string{"wordpress"}, Subdomain: "acme", Status: "provisioning"}
	r := &oneRecord{first: first}
	if err := followCorrectedOrder(context.Background(), r, r.start, "t-1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.did, []string{"end", "start"}) {
		t.Fatalf("did %v, want the first record ended before the second starts", r.did)
	}
	if r.got.TenantID != "t-1" || r.got.OrderID != "o-1" || r.got.PlanID != "m" || r.got.Subdomain != "acme" || !slices.Equal(r.got.Apps, first.Apps) {
		t.Errorf("the second record %+v is not the order of the first", r.got)
	}

	none := &oneRecord{}
	if err := followCorrectedOrder(context.Background(), none, none.start, "t-1"); err != nil || len(none.did) != 0 {
		t.Errorf("no first record: err %v, did %v; order.placed starts it", err, none.did)
	}
	down := &oneRecord{err: errors.New("store down")}
	if err := followCorrectedOrder(context.Background(), down, down.start, "t-1"); err == nil {
		t.Error("an unread record must send the event again")
	}
}

func TestTenantCreated_OnlyACorrectedOrderIsFollowedAgain(t *testing.T) {
	for _, tc := range []struct {
		corrected bool
		status    int
		want      int
	}{
		{true, http.StatusCreated, 1},
		{true, http.StatusOK, 1},
		{false, http.StatusCreated, 0},
		{true, http.StatusBadRequest, 0},
	} {
		h, _, _ := apiHarness(t, tc.status, `{"status":"committed"}`)
		followed := 0
		h.followCorrected = func(_ context.Context, tenantID string) error {
			followed++
			return nil
		}
		p := orderPayload
		p.Corrected = tc.corrected
		if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, p)); err != nil {
			t.Fatal(err)
		}
		if followed != tc.want {
			t.Errorf("corrected %v, answer %d: followed %d times, want %d", tc.corrected, tc.status, followed, tc.want)
		}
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
