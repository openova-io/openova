package handlers

// another_change_test.go — whoever changes an Organization while another change
// of it runs reads the same sentence, with the same code, for each kind of
// change, and the limit of userWait counts for the whole request (BSS-633).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/tenant/store"
)

const busySentence = "another change of this organization is still running, try again"

// toldInTime fails unless the answer is the sentence and came within the limit.
// The second on top is for the machine.
func toldInTime(t *testing.T, code int, answer string, took time.Duration) {
	t.Helper()
	var said struct{ Error, Code string }
	_ = json.Unmarshal([]byte(answer), &said)
	if code != http.StatusServiceUnavailable || said.Error != busySentence || said.Code != "organization-busy" {
		t.Errorf("answered %d %s, want 503 with the sentence and the code organization-busy", code, answer)
	}
	if took > userWait+time.Second {
		t.Errorf("answered after %s, the limit is %s", took, userWait)
	}
}

// changesOfAnOrganization is every kind of change of the Organization t-1.
var changesOfAnOrganization = []struct {
	name, method, path, body string
	// status is the Organization's status when the change is asked for.
	status string
	// noClaim: the store takes no claim for this change, so only a change of
	// the same process holds it up.
	noClaim bool
}{
	{"name", http.MethodPut, "/tenant/orgs/t-1", `{"name":"Acme Two"}`, "active", false},
	{"deletion", http.MethodDelete, "/tenant/orgs/t-1", "", "active", false},
	{"invitation", http.MethodPost, "/organizations/t-1/members", `{"email":"new@one.example","role":"member","user_id":"u-3"}`, "active", true},
	{"removal of a member", http.MethodDelete, "/tenant/orgs/t-1/members/u-2", "", "active", true},
	{"install", http.MethodPost, "/tenant/orgs/t-1/apps", `{"slug":"wordpress"}`, "active", false},
	{"uninstall", http.MethodDelete, "/organizations/t-1/apps/ghost", "", "active", false},
	{"new order for the same address", http.MethodPost, "/tenant/orgs", `{"slug":"acme","name":"Acme","plan_id":"s"}`, statusPendingPayment, false},
	{"status", http.MethodPut, "/tenant/admin/tenants/t-1/status", `{"status":"suspended"}`, "active", false},
	{"launch again", http.MethodPut, "/tenant/admin/tenants/t-1/status", `{"status":"provisioning"}`, statusFailed, false},
	{"deletion by the administrator", http.MethodDelete, "/tenant/admin/tenants/t-1", "", "active", false},
}

func TestWhoeverWaitsForAnotherChangeIsToldSo(t *testing.T) {
	t.Parallel()
	for _, change := range changesOfAnOrganization {
		t.Run(change.name+" while the other one runs", func(t *testing.T) {
			t.Parallel()
			db := &fakeDatabase{}
			putWithMembers(t, db, acme(change.status))
			h, _ := handlerOver(t, db, true)
			other, err := h.Store.(*store.Store).LockOrganization(context.Background(), "t-1")
			if err != nil {
				t.Fatal(err)
			}
			defer other.Release()

			begun := time.Now()
			code, answer := send(h.Routes(), change.method, change.path, change.body)
			toldInTime(t, code, answer, time.Since(begun))
		})
		if change.noClaim {
			continue
		}
		// The change waits twice: for a change of its own process, and then for
		// one of another process that has claimed the next version.
		t.Run(change.name+" with two waits", func(t *testing.T) {
			t.Parallel()
			db := &fakeDatabase{}
			putWithMembers(t, db, acme(change.status))
			db.put(t, "tenant_changes", map[string]any{"_id": "t-1|1", "tenant_id": "t-1", "n": int64(1), "at": time.Now()})
			h, _ := handlerOver(t, db, true)
			other, err := h.Store.(*store.Store).LockOrganization(context.Background(), "t-1")
			if err != nil {
				t.Fatal(err)
			}
			first := time.AfterFunc(3*time.Second, other.Release)
			defer first.Stop()

			begun := time.Now()
			code, answer := send(h.Routes(), change.method, change.path, change.body)
			toldInTime(t, code, answer, time.Since(begun))
		})
	}
}

// waitingOwnerStore writes a status at once; the owner's row waits.
type waitingOwnerStore struct{ *oneTenantStore }

func (waitingOwnerStore) AddMember(ctx context.Context, _ *store.Member) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(3 * userWait):
		return context.DeadlineExceeded
	}
}

// The status is written, and the owner's row still waits: the same sentence,
// for the same request sent again gives the owner his access.
func TestSetStatus_AWaitForTheOwnersRowIsToldLikeEveryOther(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	begun := time.Now()
	(&Handler{}).setStatus(rec, httptest.NewRequest(http.MethodPut, "/", nil), waitingOwnerStore{deletedOrganization()}, "t-1", "active")
	toldInTime(t, rec.Code, rec.Body.String(), time.Since(begun))
}

// The time billing takes to answer is part of the one limit.
func TestSetStatus_TheLimitCountsForAllStepsOfALaunch(t *testing.T) {
	t.Parallel()
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * time.Second)
		_, _ = w.Write([]byte(`{"order_id":"o-1","package_sku":"plan.s"}`))
	}))
	defer billing.Close()
	rec := httptest.NewRecorder()
	begun := time.Now()
	(&Handler{BillingURL: billing.URL}).setStatus(rec, httptest.NewRequest(http.MethodPut, "/", nil), waitingStore{parkedOrder()}, "t-1", statusProvisioning)
	toldInTime(t, rec.Code, rec.Body.String(), time.Since(begun))
}

// An offer that is slow because the wait used the time up is no broken offer.
func TestPlanAllows_TheEndOfTheTimeIsNoBrokenOffer(t *testing.T) {
	h, _ := handlerOver(t, &fakeDatabase{}, true)
	over, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	rec := httptest.NewRecorder()
	if h.planAllows(over, rec, "s", "plan.s", nil, nil, nil, nil) || !strings.Contains(rec.Body.String(), "organization-busy") {
		t.Errorf("%d %s, want the end of the wait", rec.Code, rec.Body)
	}
}
