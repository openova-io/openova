package handlers

import "testing"

// Only billing knows whether an order is paid. That its first workflow ended
// says nothing about it: the customer can still pay, can order the name again,
// and no press launches the order.
func TestAnOrderNobodyPaidIsNotCalledPaid(t *testing.T) {
	s := givenUp(t)
	if got := paymentRefusal(&s.t); got != "" {
		t.Errorf("the payment is refused with %q", got)
	}
	if got := takenSlugRefusal(&s.t, s.t.OwnerID, s.t.ParentDomain, true, func(string) bool { return true }); got != "" {
		t.Errorf("the owner's own order is refused with %q", got)
	}
	if relaunchable(&s.t) {
		t.Error("an order nobody paid can be launched again")
	}
}
