package recordoverlap

import (
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// A change whose process died leaves its claim. The next change of the same
// Organization passes over it and closes its version with a row of its own in
// the collection of the Organizations, which stays as long as the Organization.
// That row is no Organization: the rehearsal neither copies nor counts it.
func TestAClosedVersionIsNoOrganization(t *testing.T) {
	s := newStage(t)
	must(t, s.written.EnsureIndexes(t.Context()))
	s.organization("org-1", 2)
	s.organization("org-2", 2)
	one, other := store.New(client, s.name), store.New(client, s.name)
	clocksApart(one, other)
	s.insert("tenant_changes", bson.D{{Key: "_id", Value: "org-1|1"}, {Key: "tenant_id", Value: "org-1"},
		{Key: "n", Value: int64(1)}, {Key: "at", Value: time.Now()}})
	_, err := other.UpdateTenant(t.Context(), "org-1", func(o *store.Tenant) error { o.Name = "Another"; return nil })
	must(t, err)
	n, err := s.docs.Collection("tenants").CountDocuments(t.Context(), bson.D{{Key: "closed_for", Value: "org-1"}})
	must(t, err)
	if n == 0 {
		t.Fatal("no version was closed: this test shows nothing")
	}

	report := s.rehearse(t.Context())
	isResult(t, report, store.RehearsalWouldSucceed)
	if report.Organizations != (store.MoveSums{Read: 2, Copied: 2}) || report.Members != (store.MoveSums{Read: 6, Copied: 6}) {
		t.Errorf("the sums are %+v and %+v", report.Organizations, report.Members)
	}
	if len(report.Findings) != 0 {
		t.Errorf("the findings are %+v", report.Findings)
	}
}
