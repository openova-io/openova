package store

import "time"

// PendingOrder is a settled change order that is on its way to the
// Organization's file. The record takes its purchase, and names it, when
// provisioning says that the file carries it (provision.order_ended); until
// then the order is open in billing. A failed one stays here and goes out again.
type PendingOrder struct {
	OrderID string `bson:"order_id" json:"order_id"`
	// Bought is the purchase as it goes onto the record (Tenant.ApplyPurchase).
	Bought Commerce `bson:"bought" json:"-"`
	// SentAt is when it last went to provisioning. nil: the first time has not
	// ended, or nobody knows how.
	SentAt *time.Time `bson:"sent_at,omitempty" json:"sent_at,omitempty"`
	// Ended says that provisioning gave up on what went out at SentAt.
	Ended bool `bson:"ended,omitempty" json:"-"`
	// Failure is why it is not in force although it was tried. It stays until
	// the order is in force, also while it is tried again.
	Failure string `bson:"failure,omitempty" json:"-"`
}

// OrderPending reports whether the order is on its way to this Organization.
func (t *Tenant) OrderPending(orderID string) bool {
	return t.PendingOrder != nil && t.PendingOrder.OrderID == orderID
}

// OrderEnded writes what became of a pending order: failure is "" when the
// Organization's file carries it. false: the record waits for no such outcome.
func (t *Tenant) OrderEnded(orderID, failure string) bool {
	if !t.OrderPending(orderID) {
		return false
	}
	p := *t.PendingOrder
	if failure == "" {
		t.ApplyPurchase(p.Bought)
		t.PendingOrder = nil
		return true
	}
	p.Ended, p.Failure = true, failure
	t.PendingOrder = &p
	return true
}
