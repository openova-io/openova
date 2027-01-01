package store

import (
	"encoding/json"
	"slices"
	"time"
)

// PendingOrder is a settled change order that is on its way to the
// Organization's file. The record takes its purchase, and names it, when
// provisioning says that the file carries it (provision.order_ended); until
// then the order is open in billing. A failed one stays here and goes out again.
type PendingOrder struct {
	OrderID string `bson:"order_id" json:"order_id"`
	// Bought is the purchase as it goes onto the record (Tenant.ApplyPurchase).
	Bought Commerce `bson:"bought" json:"-"`
	// AskedAt is when this try began: the answer to it names that time or a
	// later one (events.ProvisionOrderEndedPayload).
	AskedAt time.Time `bson:"asked_at,omitempty" json:"-"`
	// Doubt is when the last try began that broke off on its way out: nobody
	// knows whether provisioning got it.
	Doubt *time.Time `bson:"doubt,omitempty" json:"-"`
	// SentAt is when it last went to provisioning. nil: the first time has not
	// ended, or nobody knows how.
	SentAt *time.Time `bson:"sent_at,omitempty" json:"sent_at,omitempty"`
	// Ended says that provisioning gave up on what went out at SentAt.
	Ended bool `bson:"ended,omitempty" json:"-"`
	// Failure is why it is not in force although it was tried. It stays until
	// the order is in force, also while it is tried again.
	Failure string `bson:"failure,omitempty" json:"-"`
}

// MarshalJSON adds what the Organization console names the change by: its plan
// and when it was ordered.
func (p PendingOrder) MarshalJSON() ([]byte, error) {
	type plain PendingOrder
	return json.Marshal(struct {
		plain
		PackageSKU string     `json:"package_sku,omitempty"`
		OrderedAt  *time.Time `json:"ordered_at,omitempty"`
	}{plain(p), p.Bought.PackageSKU, p.Bought.OrderedAt})
}

// OrderPending reports whether the order is on its way to this Organization.
func (t *Tenant) OrderPending(orderID string) bool {
	return t.PendingOrder != nil && t.PendingOrder.OrderID == orderID
}

// WithdrawOrder takes a change that is not in force off the record for good.
func (t *Tenant) WithdrawOrder(orderID string) {
	if t.OrderPending(orderID) {
		t.PendingOrder = nil
	}
	if !slices.Contains(t.WithdrawnOrders, orderID) {
		t.WithdrawnOrders = append(slices.Clone(t.WithdrawnOrders), orderID)
	}
}

// OrderEnded writes what became of a pending order: failure is "" when the
// Organization's file carries it. asked is the try it is the outcome of. false:
// the record waits for no such outcome. A success counts whichever try it was; a
// failure only for the newest one, because another may be on its way.
func (t *Tenant) OrderEnded(orderID, failure string, asked time.Time) bool {
	if !t.OrderPending(orderID) {
		return false
	}
	p := *t.PendingOrder
	if failure == "" {
		t.ApplyPurchase(p.Bought)
		t.PendingOrder = nil
		return true
	}
	if asked.Before(p.AskedAt) {
		return false
	}
	p.Ended, p.Failure = true, failure
	t.PendingOrder = &p
	return true
}
