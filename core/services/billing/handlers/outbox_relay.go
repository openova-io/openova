package handlers

import "github.com/openova-io/openova/core/services/shared/outbox"

// OutboxRelay sends billing's outbox rows on the bus: the
// catalyst.billing.order.placed event of a paid order; the
// catalyst.wallet.credited.v1 event of a redeemed voucher, which lets the
// engine settle the customer's open invoices at once; and the
// catalyst.erasure.requested.v1 and catalyst.erasure.answered.v1 events of a
// customer's erasure. It is the relay every service with an outbox shares.
type OutboxRelay = outbox.Relay
