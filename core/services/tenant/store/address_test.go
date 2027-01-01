package store

import (
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// An Organization's address is set once, at its creation: a stored record is
// read with its slug as its subdomain, and with everything else as it is.
func TestARecordIsReadWithItsOwnAddress(t *testing.T) {
	due := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	want := Tenant{
		ID: "t-1", Slug: "acme", Subdomain: "acme", Name: "Acme", PlanID: "s", Status: "active",
		Apps: []string{"wordpress"}, AddOns: []string{}, CustomDomains: []string{},
		AppStates:  map[string]string{"wordpress": "installed"},
		AppConfigs: map[string]map[string]any{"wordpress": {"replicas": int32(2)}},
		AnnounceBy: &due, AnnounceClaim: 2, Version: 7, VersionKey: "t-1|7", CreatedAt: due, UpdatedAt: due,
	}
	for _, subdomain := range []string{"acme", "another", ""} {
		stored := want
		stored.Subdomain = subdomain
		raw, err := bson.Marshal(stored)
		if err != nil {
			t.Fatal(err)
		}
		if held := bson.Raw(raw).Lookup("subdomain").StringValue(); held != subdomain {
			t.Fatalf("the record holds %q, want %q", held, subdomain)
		}
		var got Tenant
		if err := bson.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("a record with the subdomain %q is read as\n %+v\nwant\n %+v", subdomain, got, want)
		}
	}
}
