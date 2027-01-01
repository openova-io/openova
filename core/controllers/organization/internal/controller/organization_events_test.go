package controller

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// TestReadsOrganizationEvents: catalyst.tenant.created, in the stored form the
// Organization service's outbox sends (docs/contracts/C3-examples), stamps the
// Organization it names with the event's own time. The CloudEvents form carries
// its time under another name, so it cannot stamp that time: the bridge would
// stamp a new one at every delivery and never see a repeat as a repeat.
func TestReadsOrganizationEvents(t *testing.T) {
	const eventTime = "2027-01-02T03:04:05.678901Z"
	legacy, err := os.ReadFile("../../../../../docs/contracts/C3-examples/" + natsbus.SubjectTenantCreated + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var e natsbus.Event
	if err := json.Unmarshal(legacy, &e); err != nil {
		t.Fatal(err)
	}
	cloud, err := json.Marshal(map[string]any{
		"specversion": "1.0", "id": e.ID, "source": e.Source, "type": "io.openova." + natsbus.SubjectTenantCreated,
		"subject": e.TenantID, "time": e.Timestamp, "datacontenttype": "application/json", "data": e.Data,
	})
	if err != nil {
		t.Fatal(err)
	}

	// deliver decodes wire as the subscriber does and returns the annotations
	// and the version of the Organization after n deliveries.
	deliver := func(wire []byte, n int) (map[string]string, string) {
		t.Helper()
		bridge := newBridgeFixture(t, &orgapi.Organization{
			ObjectMeta: metav1.ObjectMeta{Name: "acme"},
			Spec:       orgapi.OrganizationSpec{Slug: "acme"},
		})
		for range n {
			var ev natsbus.Event
			if err := json.Unmarshal(wire, &ev); err != nil {
				t.Fatal(err)
			}
			if err := bridge.HandleTenantCreated(context.Background(), &ev); err != nil {
				t.Fatal(err)
			}
		}
		var org orgapi.Organization
		if err := bridge.Client.Get(context.Background(), types.NamespacedName{Name: "acme"}, &org); err != nil {
			t.Fatal(err)
		}
		return org.GetAnnotations(), org.GetResourceVersion()
	}

	got, version := deliver(legacy, 1)
	if got[AnnotationLastNATSSubject] != natsbus.SubjectTenantCreated || got[AnnotationLastNATSObservedAt] != eventTime {
		t.Fatalf("annotations %v, want %s observed at %s", got, natsbus.SubjectTenantCreated, eventTime)
	}
	if _, twice := deliver(legacy, 2); twice != version {
		t.Errorf("a second delivery of the event wrote the Organization again: version %s, then %s", version, twice)
	}
	if got, _ := deliver(cloud, 1); got[AnnotationLastNATSObservedAt] == eventTime {
		t.Error("the CloudEvents form stamped the event's time: this test would not see a wrong envelope")
	}
}
