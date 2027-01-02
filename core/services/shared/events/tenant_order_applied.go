package events

import "time"

// TenantOrderAppliedPayload is the canonical shape of the
// `tenant.order_applied` event: a settled order changed the purchase of an
// Organization that already runs. It carries the whole purchase as it stands
// after the order, in the fields of tenant.created, so that a consumer writes a
// state and never adds a difference. OrderedAt orders two such events: the
// later order wins, whichever arrives last.
type TenantOrderAppliedPayload struct {
	TenantCreatedPayload
	OrderedAt time.Time `json:"ordered_at"`
}
