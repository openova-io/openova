package events

import "time"

// ProvisionOrderEndedPayload is the canonical shape of the
// `provision.order_ended` event: what became of a tenant.order_applied. Without
// an Error the Organization's file carries the order or a later one. With one it
// does not, and provisioning does not try this event again: the tenant service
// keeps the order open. AskedAt is the time of the tenant.order_applied it
// answers: an order that failed goes out again, and only the answer to the newest
// one says that nothing is on its way any more.
type ProvisionOrderEndedPayload struct {
	OrderID string    `json:"order_id"`
	Error   string    `json:"error,omitempty"`
	AskedAt time.Time `json:"asked_at"`
}
