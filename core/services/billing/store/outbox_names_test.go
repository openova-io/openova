package store

import "github.com/openova-io/openova/core/services/shared/outbox"

// The names under which this package's tests know the shared outbox's
// identifier.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

var (
	newOutboxID = outbox.NewID
	encodeULID  = outbox.EncodeID
)
