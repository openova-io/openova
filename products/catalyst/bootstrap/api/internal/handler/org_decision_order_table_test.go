// org_decision_order_table_test.go — the receiver's side of the order table
// of entitlement decisions (BSS-111). The billing engine sends each decision
// as an event of catalyst.entitlement.decision.v1 with its decisionId and
// sequence (BSS-112: there is no HTTP route for it any more);
// intent.HandleEntitlementEvent applies a decision only when its sequence is
// above the one the Organization's file carries. The engine's side of the
// same table is products/chargeback/internal/store/decisions_integration_test.go.
//
// Every payload of this table, with the Organization and the decision added,
// is validated against docs/contracts/C3-entitlement-decision-v1.schema.json,
// the schema the engine's tests validate its payloads against.
package handler

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// decisionSchemaPath is the payload schema of contract C3, from this folder.
const decisionSchemaPath = "../../../../../../docs/contracts/C3-entitlement-decision-v1.schema.json"

// entitlementEventBody is the delivery of one decision as the engine
// publishes it: a CloudEvent whose id and subject are the payload's
// decisionId and organization.
func entitlementEventBody(t *testing.T, payload map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := payload["decisionId"].(string)
	org, _ := payload["organization"].(string)
	b, err := json.Marshal(natsbus.CloudEvent{SpecVersion: "1.0", ID: id, Type: "io.openova.catalyst.entitlement.decision.v1",
		Source: "chargeback/example.invalid", Subject: org, Time: time.Now().UTC(), DataContentType: "application/json", Data: data})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestEntitlementEvent_OrderTable(t *testing.T) {
	raw, err := os.ReadFile(decisionSchemaPath)
	if err != nil {
		t.Fatalf("the payload schema of contract C3 cannot be read: %v", err)
	}
	c := jsonschema.NewCompiler()
	c.Draft, c.AssertFormat = jsonschema.Draft2020, true
	if err := c.AddResource("decision.json", strings.NewReader(string(raw))); err != nil {
		t.Fatal(err)
	}
	schema, err := c.Compile("decision.json")
	if err != nil {
		t.Fatal(err)
	}

	// Two decisions as the engine numbers them: a ULID and the clock in
	// milliseconds, or the newest plus one.
	const idA, idB = "01KBGQ8X0000000000000000AA", "01KBGQ8X0000000000000000BB"
	type delivery struct {
		action, body string
		applied      bool // a commit (else acknowledged with nothing committed)
	}
	cells := []struct {
		name        string
		deliveries  []delivery
		suspended   bool
		reason      string
		commits     int
		decisionID  string
		decisionSeq string
	}{
		{"the same decision delivered twice is applied once", []delivery{
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, true},
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, false},
		}, true, "Invoice 131 is 30 days overdue", 1, idA, "1764230400000"},
		{"the older decision after the newer is ignored, never applied over it", []delivery{
			{"resume", `{"decisionId":"` + idB + `","sequence":1764230400001}`, true},
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, false},
		}, false, "", 1, idB, "1764230400001"},
		{"a gap in the sequence is applied", []delivery{
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, true},
			{"resume", `{"decisionId":"` + idB + `","sequence":1764234000000}`, true},
		}, false, "", 2, idB, "1764234000000"},
		{"a redelivery after a timeout whose first attempt arrived is the same decision and changes nothing", []delivery{
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, true},
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 31 days overdue","sequence":1764230400000}`, false},
		}, true, "Invoice 131 is 30 days overdue", 1, idA, "1764230400000"},
		{"two replicas deciding at once: the higher sequence wins whatever the arrival order", []delivery{
			{"resume", `{"decisionId":"` + idB + `","sequence":1764230400001}`, true},
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, false},
			{"resume", `{"decisionId":"` + idB + `","sequence":1764230400001}`, false},
		}, false, "", 1, idB, "1764230400001"},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, cell := range cells {
		t.Run(cell.name, func(t *testing.T) {
			h, dyn := newOrgSuspendHarness(t)
			rec := store.OrganizationProvisionRecord{OrganizationID: "t-acme", Subdomain: "acme", AdminEmail: "owner@acme.omani.homes", CompanyName: "Acme", DomainMode: store.OrganizationDomainFreeSubdomain, State: store.STSDone}
			if err := h.orgTenantDeps.Store.Save(&rec); err != nil {
				t.Fatal(err)
			}
			if err := ensureOrganizationCR(context.Background(), dyn, rec, "otech.example"); err != nil {
				t.Fatal(err)
			}
			for i, d := range cell.deliveries {
				var payload map[string]any
				if err := json.Unmarshal([]byte(d.body), &payload); err != nil {
					t.Fatal(err)
				}
				payload["organization"], payload["decision"] = "acme", d.action
				if err := schema.Validate(payload); err != nil {
					t.Fatalf("delivery %d: the payload %s is none the engine can send: %v", i, d.body, err)
				}
				var refusal string
				before := len(orgSim(t, h).Commits())
				acked := intent.HandleEntitlementEvent(context.Background(), h.orgIntent, entitlementEventBody(t, payload), log,
					func(_ context.Context, _, reason string) { refusal = reason })
				after := len(orgSim(t, h).Commits())
				if !acked || refusal != "" || (after > before) != d.applied {
					t.Fatalf("delivery %d %s %s: acknowledged %v, refused %q, %d new commits; want applied %v",
						i, d.action, d.body, acked, refusal, after-before, d.applied)
				}
			}
			s, why, _ := orgSuspendedOnCR(t, dyn, "acme")
			ann := orgSim(t, h).orgFile(t, "acme").GetAnnotations()
			if s != cell.suspended || why != cell.reason || len(orgSim(t, h).Commits()) != cell.commits ||
				ann[intent.DecisionIDAnnotation] != cell.decisionID || ann[intent.DecisionSeqAnnotation] != cell.decisionSeq {
				t.Fatalf("suspended %v %q, %d commits, decision %s %s; want %v %q, %d commits, decision %s %s",
					s, why, len(orgSim(t, h).Commits()), ann[intent.DecisionIDAnnotation], ann[intent.DecisionSeqAnnotation],
					cell.suspended, cell.reason, cell.commits, cell.decisionID, cell.decisionSeq)
			}
		})
	}
}
