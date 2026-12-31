package handlers

import "github.com/openova-io/openova/core/services/shared/outbox"

// OutboxRelay sends billing's outbox rows on the bus: today the
// catalyst.wallet.credited.v1 event of a redeemed voucher, which lets the
// engine settle the customer's open invoices at once. It is the relay every
// service with an outbox shares.
type OutboxRelay = outbox.Relay
