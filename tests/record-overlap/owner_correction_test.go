package recordoverlap

import (
	"context"
	"strconv"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
)

const (
	refusedAddress = "refused@example.com"
	oneAddress     = "one@example.com"
	otherAddress   = "other@example.com"
)

// settledPurchase is what the settled order of a corrected one bought.
var settledPurchase = store.Commerce{OrderID: "o-1"}

func orderWithARefusedAddress(t *testing.T, s *store.Store, status string) *store.Tenant {
	t.Helper()
	o := &store.Tenant{Slug: "example", OwnerID: "owner", OwnerEmail: refusedAddress, Status: status, Apps: []string{unpaidApp}}
	must(t, s.CreateTenant(context.Background(), o))
	return o
}

// Two corrections of one order at once, each in another process: exactly one of
// them gets the record, and the record names its address.
func TestTwoProcessesCorrectTheOwnerOnce(t *testing.T) {
	for _, status := range []string{unpaid, launched, "failed"} {
		t.Run(status, func(t *testing.T) {
			one, other := twoProcesses(t)
			ctx := context.Background()
			wrong := 0
			for range rounds {
				o := orderWithARefusedAddress(t, one, status)
				run, claims := "1", int64(1)
				if status == unpaid {
					run, claims = "", 0
				}
				won := map[string]*store.Tenant{oneAddress: nil, otherAddress: nil}
				var a, b *store.Tenant
				var errA, errB error
				atOnce(func() {
					a, errA = one.CorrectOwner(ctx, o.ID, status, refusedAddress, oneAddress, launched, run, settledPurchase)
				}, func() {
					b, errB = other.CorrectOwner(ctx, o.ID, status, refusedAddress, otherAddress, launched, run, settledPurchase)
				})
				must(t, errA)
				must(t, errB)
				won[oneAddress], won[otherAddress] = a, b
				got := read(t, one, o.ID)
				if (a == nil) == (b == nil) || won[got.OwnerEmail] == nil || got.AnnounceClaim != claims {
					wrong++
				}
			}
			t.Logf("%d rounds: not corrected exactly once in %d", rounds, wrong)
			if wrong > 0 {
				t.Errorf("of %d rounds, the address was not corrected exactly once in %d", rounds, wrong)
			}
		})
	}
}

// The payment settles in one process while the owner corrects the address in
// another. The paid launch always stands, and the correction only when it says so.
func TestACorrectionInAnotherProcessAndTheLaunchBothStay(t *testing.T) {
	one, other := twoProcesses(t)
	ctx := context.Background()
	wrong := 0
	for range rounds {
		o := orderWithARefusedAddress(t, one, unpaid)
		var won bool
		var corrected *store.Tenant
		var err error
		atOnce(launch(t, one, o.ID, unpaid, "", &won), func() {
			corrected, err = other.CorrectOwner(ctx, o.ID, unpaid, refusedAddress, oneAddress, launched, "", store.Commerce{})
		})
		must(t, err)
		got := read(t, one, o.ID)
		if !won || got.Status != launched || (got.OwnerEmail == oneAddress) != (corrected != nil) {
			wrong++
		}
	}
	t.Logf("%d rounds: the launch or the correction was lost in %d", rounds, wrong)
	if wrong > 0 {
		t.Errorf("of %d rounds, the launch or the correction was lost in %d", rounds, wrong)
	}
}

// The launch of a correction is announced under a claim of its own: it cannot be
// taken over before its process had its time, and once it is taken over the
// first announcer takes nothing back.
func TestACorrectionAnnouncesUnderItsOwnClaim(t *testing.T) {
	ctx := context.Background()
	one, other := twoProcesses(t)
	clocksApart(one, other)
	o := orderWithARefusedAddress(t, one, unpaid)
	l, err := one.LaunchTenant(ctx, o.ID, unpaid, launched, "", store.Commerce{})
	must(t, err)
	// The other process sees the first announcement missing.
	if taken, err := other.TakeOverAnnouncement(ctx, o.ID, launched, store.Commerce{}); err != nil || taken != nil {
		t.Fatalf("the first look took the announcement over: %v, %v", taken, err)
	}
	c, err := one.CorrectOwner(ctx, o.ID, launched, refusedAddress, oneAddress, launched, strconv.Itoa(1), settledPurchase)
	must(t, err)
	if c == nil || c.AnnounceClaim != l.AnnounceClaim+1 {
		t.Fatalf("the correction left the record %+v, want the claim after %d", c, l.AnnounceClaim)
	}
	if taken, err := other.TakeOverAnnouncement(ctx, o.ID, launched, store.Commerce{}); err != nil || taken != nil {
		t.Fatalf("the announcement of the correction was taken over at once: %v, %v", taken, err)
	}
	taken, err := other.TakeOverAnnouncement(ctx, o.ID, launched, store.Commerce{})
	must(t, err)
	if taken == nil {
		t.Fatal("the overdue announcement was not taken over")
	}
	if back, err := one.TakeBackLaunch(ctx, c, "failed", "no broker"); err != nil || back {
		t.Errorf("the first announcer took the launch back: %v, %v", back, err)
	}
	if got := read(t, one, o.ID); got.Status != launched || got.OwnerEmail != oneAddress {
		t.Errorf("status %q with the address %q, want %q with %q", got.Status, got.OwnerEmail, launched, oneAddress)
	}
}
