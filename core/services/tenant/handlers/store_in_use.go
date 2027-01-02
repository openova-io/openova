package handlers

import "github.com/openova-io/openova/core/services/tenant/store"

// storeInUse is the store that the marker of the move names (store.InUse).
type storeInUse interface {
	records
	Events() store.Events
}

// WorkOn puts the handler on the store in use and returns the two event
// consumers on the same one. h.Producer is the broker when it is called.
//
// The handler then gives the events of its changes to the store, which brings
// them to the broker. The consumer keeps the broker itself: the result of an
// app waits on the record and goes out from there under an id of its own
// (tellAppResults), which the store's outbox would replace. The cleanup keeps it
// too: it sends on a report of the Organization controller (nameTheRecord), and
// out of the outbox that would be an order of this service.
func (h *Handler) WorkOn(s storeInUse) (*ConsumerHandler, *MembersCleanupConsumer) {
	broker := h.Producer
	h.Store, h.Producer, h.invitations = s, s.Events(), newInvitationLimit()
	return &ConsumerHandler{Store: s, Producer: broker}, &MembersCleanupConsumer{Store: s, Producer: broker}
}
