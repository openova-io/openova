// org_decision_order_table_test.go — the receiver's side of the order table
// of entitlement decisions (BSS-111). The billing engine sends each decision
// with its decisionId and sequence; the internal routes apply a decision only
// when its sequence is above the one the Organization's file carries. The
// engine's side of the same table is
// products/chargeback/internal/store/decisions_integration_test.go.
//
// Every body of this table, with the Organization and the decision of its
// route added, is a valid payload of catalyst.entitlement.decision.v1: the
// schema docs/contracts/C3-entitlement-decision-v1.schema.json is the one the
// engine's tests validate its payloads against.
package handler

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// decisionSchemaPath is the payload schema of contract C3, from this folder.
const decisionSchemaPath = "../../../../../../docs/contracts/C3-entitlement-decision-v1.schema.json"

func TestInternalOrgDecision_OrderTable(t *testing.T) {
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
	type post struct {
		action, body string
		applied      bool // a commit (else 200 and noop: nothing committed)
	}
	cells := []struct {
		name        string
		posts       []post
		suspended   bool
		reason      string
		commits     int
		decisionID  string
		decisionSeq string
	}{
		{"the same decision delivered twice is applied once", []post{
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, true},
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, false},
		}, true, "Invoice 131 is 30 days overdue", 1, idA, "1764230400000"},
		{"the older decision after the newer is ignored, never applied over it", []post{
			{"resume", `{"decisionId":"` + idB + `","sequence":1764230400001}`, true},
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, false},
		}, false, "", 1, idB, "1764230400001"},
		{"a gap in the sequence is applied", []post{
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, true},
			{"resume", `{"decisionId":"` + idB + `","sequence":1764234000000}`, true},
		}, false, "", 2, idB, "1764234000000"},
		{"a retry after a timeout whose first attempt arrived is the same decision and changes nothing", []post{
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, true},
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 31 days overdue","sequence":1764230400000}`, false},
		}, true, "Invoice 131 is 30 days overdue", 1, idA, "1764230400000"},
		{"two replicas deciding at once: the higher sequence wins whatever the arrival order", []post{
			{"resume", `{"decisionId":"` + idB + `","sequence":1764230400001}`, true},
			{"suspend", `{"decisionId":"` + idA + `","reason":"Invoice 131 is 30 days overdue","sequence":1764230400000}`, false},
			{"resume", `{"decisionId":"` + idB + `","sequence":1764230400001}`, false},
		}, false, "", 1, idB, "1764230400001"},
	}
	for _, cell := range cells {
		t.Run(cell.name, func(t *testing.T) {
			h, core, dyn := newInternalOrgSuspendHarness(t)
			installTokenReviewReactor(t, core, chargebackSAUsername)
			for i, p := range cell.posts {
				var event map[string]any
				if err := json.Unmarshal([]byte(p.body), &event); err != nil {
					t.Fatal(err)
				}
				event["organization"], event["decision"] = "acme", p.action
				if err := schema.Validate(event); err != nil {
					t.Fatalf("post %d: the body %s is no payload the engine can send: %v", i, p.body, err)
				}
				before := len(orgSim(t, h).Commits())
				w := callInternalOrgSuspend(t, h, http.MethodPost, "acme", p.action, "tok", p.body)
				var out struct{ Noop bool }
				_ = json.Unmarshal(w.Body.Bytes(), &out)
				after := len(orgSim(t, h).Commits())
				if w.Code != http.StatusOK || out.Noop == p.applied || (after > before) != p.applied {
					t.Fatalf("post %d %s %s = %d %s with %d new commits; want applied %v", i, p.action, p.body, w.Code, w.Body.String(), after-before, p.applied)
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
