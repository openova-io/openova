package store

import (
	"encoding/json"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestOneDocumentHoldsTheDomainAndItsEvent reads back the one document
// CreateDomain writes: the domain's fields where every reader looks for them,
// and the event beside them.
func TestOneDocumentHoldsTheDomainAndItsEvent(t *testing.T) {
	d := &Domain{ID: "domain-0001", TenantID: "org-0001", Domain: "shop.example.com", Type: "byod"}
	record, err := newRegistration(d)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := bson.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}

	var asDomain Domain
	if err := bson.Unmarshal(raw, &asDomain); err != nil || asDomain != *d {
		t.Fatalf("the document as a domain: %+v, %v, want %+v", asDomain, err, *d)
	}

	var back registration
	if err := bson.Unmarshal(raw, &back); err != nil || back.Outgoing == nil {
		t.Fatalf("the document has no event: %v", err)
	}
	event := back.event()
	want, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(event.ID) != 26 || event.Subject != "catalyst.domain.registered" || event.CESubject != "org-0001" ||
		string(event.Payload) != string(want) || event.CreatedAt.IsZero() {
		t.Fatalf("event: %+v", event)
	}
}

// TestEventWithoutItsOrganizationIsRefused: the reader would drop such an event.
func TestEventWithoutItsOrganizationIsRefused(t *testing.T) {
	if _, err := newRegistration(&Domain{Domain: "shop.example.com"}); err == nil {
		t.Fatal("made an event that names no Organization")
	}
}
