package store

import (
	"slices"

	"go.mongodb.org/mongo-driver/v2/event"
)

// WhenBack calls notice each time the document store is reachable after it was
// not, the first connection included. The driver watches its connections anyway,
// so a service that holds a write the store refused needs no clock to try again.
// notice runs under a lock of the driver: it must not wait and must not use the
// store.
func WhenBack(notice func()) *event.ServerMonitor {
	known := func(d event.TopologyDescription) bool {
		return slices.ContainsFunc(d.Servers, func(s event.ServerDescription) bool { return s.Kind != "" && s.Kind != "Unknown" })
	}
	return &event.ServerMonitor{TopologyDescriptionChanged: func(e *event.TopologyDescriptionChangedEvent) {
		if known(e.NewDescription) && !known(e.PreviousDescription) {
			notice()
		}
	}}
}
