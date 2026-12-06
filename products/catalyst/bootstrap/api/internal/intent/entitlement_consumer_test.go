package intent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// decisionSource is the CloudEvents source of the billing engine of
// example.invalid: the actor a decision event names.
const decisionSource = "chargeback/example.invalid"

// Decision identifiers: ULIDs, as the billing engine names its decisions.
const (
	decisionID1 = "01JCE0R6N00000000000000001"
	decisionID2 = "01JCE0R6N00000000000000002"
	decisionID3 = "01JCE0R6N00000000000000003"
	decisionID4 = "01JCE0R6N00000000000000004"
)

// gitDown is flux while Git cannot be reached: down calls of Commit fail
// with gitwrite.ErrUnavailable, then it commits.
type gitDown struct {
	*flux
	mu   sync.Mutex
	down int
}

func (w *gitDown) left() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.down
}

func (w *gitDown) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	w.mu.Lock()
	if w.down > 0 {
		w.down--
		w.mu.Unlock()
		return gitwrite.Result{}, gitwrite.ErrUnavailable
	}
	w.mu.Unlock()
	return w.flux.Commit(ctx, c)
}

// decisionEvent is a CloudEvent of EntitlementSubject as the billing engine
// sends it: the id and subject are the decision's identifier and
// Organization, and the data has the fields of the contract's schema, until
// only when it is not empty.
func decisionEvent(id string, seq int64, org, kind, until string) natsbus.CloudEvent {
	data := map[string]any{"decisionId": id, "sequence": seq, "organization": org, "decision": kind, "reason": "invoice 7 is overdue"}
	if until != "" {
		data["until"] = until
	}
	b, _ := json.Marshal(data)
	return natsbus.CloudEvent{SpecVersion: "1.0", ID: id, Type: "io.openova.catalyst.entitlement.decision.v1", Source: decisionSource,
		Subject: org, Time: time.Now().UTC(), DataContentType: "application/json", Data: b}
}

func eventBody(ce natsbus.CloudEvent) []byte {
	b, _ := json.Marshal(ce)
	return b
}

// decisionTrailers are the Decision-Id trailers of the commits, in order.
func decisionTrailers(f *flux) []string {
	var out []string
	for _, c := range f.Commits() {
		if i := strings.Index(c.Message, "\nDecision-Id: "); i >= 0 {
			out = append(out, strings.SplitN(c.Message[i+len("\nDecision-Id: "):], "\n", 2)[0])
		}
	}
	return out
}

// orgState is what the file of acme holds of the decisions: suspended,
// suspendReason, overageStoppedUntil, overageStopReason, the decision's
// identifier and sequence, and the two actor annotations, joined by "|".
func orgState(t *testing.T, f *flux) string {
	t.Helper()
	obj, _ := orgFileOf(t, f, "acme")
	spec, _ := obj.Object["spec"].(map[string]interface{})
	ann := obj.GetAnnotations()
	return strings.Join([]string{"suspended=" + toString(spec["suspended"]), "reason=" + toString(spec["suspendReason"]),
		"until=" + toString(spec["overageStoppedUntil"]), "stop-reason=" + toString(spec["overageStopReason"]),
		"id=" + ann["catalyst.openova.io/decision-id"], "seq=" + ann["catalyst.openova.io/decision-seq"],
		"suspend-actor=" + ann["orgs.openova.io/suspend-actor"], "overage-actor=" + ann["orgs.openova.io/overage-stop-actor"]}, "|")
}

func toString(v interface{}) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// TestHandleEntitlementEvent: a decision is committed once to the file of its
// Organization with its trailer and the engine as its actor; the same
// decision again and an older decision after a newer one are acknowledged
// without a commit; while Git cannot be reached or the Organizations are not
// adopted the event is not acknowledged; an event no delivery can change is
// acknowledged and refused.
func TestHandleEntitlementEvent(t *testing.T) {
	ctx, log := context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil))
	f, _, d := newTest(t)
	putOrgFile(t, f, organization("acme"))
	git := &gitDown{flux: f}
	d.Git = git
	ready := func(context.Context) (Deps, error) { return d, nil }
	notReady := func(context.Context) (Deps, error) { return Deps{}, ErrOrganizationsNotReady }
	var refusals []string
	refused := func(_ context.Context, id, reason string) { refusals = append(refusals, id+": "+reason) }
	step := func(name string, deps func(context.Context) (Deps, error), body []byte, wantAck bool, wantTrailers string, wantRefusals int, wantState string) {
		t.Helper()
		if ack := HandleEntitlementEvent(ctx, deps, body, log, refused); ack != wantAck {
			t.Fatalf("%s: acknowledged %v, want %v", name, ack, wantAck)
		}
		if got := strings.Join(decisionTrailers(f), ","); got != wantTrailers || len(refusals) != wantRefusals {
			t.Fatalf("%s: commits with Decision-Id %q, refusals %q; want %q and %d", name, got, refusals, wantTrailers, wantRefusals)
		}
		if got := orgState(t, f); got != wantState {
			t.Fatalf("%s: the file of acme holds\n%s\nwant\n%s", name, got, wantState)
		}
	}
	const (
		untouched = "suspended=|reason=|until=|stop-reason=|id=|seq=|suspend-actor=|overage-actor="
		suspended = "suspended=true|reason=invoice 7 is overdue|until=|stop-reason=|id=" + decisionID2 + "|seq=2|suspend-actor=" + decisionSource + "|overage-actor="
		resumed   = "suspended=false|reason=|until=|stop-reason=|id=" + decisionID3 + "|seq=3|suspend-actor=" + decisionSource + "|overage-actor="
		stopped   = "suspended=false|reason=|until=2026-11-01T00:00:00Z|stop-reason=invoice 7 is overdue|id=" + decisionID4 + "|seq=4|suspend-actor=" + decisionSource + "|overage-actor=" + decisionSource
	)
	suspend2 := eventBody(decisionEvent(decisionID2, 2, "acme", "suspend", ""))
	step("suspend, sequence 2, while the Organizations are not adopted", notReady, suspend2, false, "", 0, untouched)
	step("suspend, sequence 2, with no dependencies at all", nil, suspend2, false, "", 0, untouched)
	step("suspend, sequence 2", ready, suspend2, true, decisionID2, 0, suspended)
	step("suspend, sequence 2, delivered again", ready, suspend2, true, decisionID2, 0, suspended)
	step("resume, sequence 1, after sequence 2", ready, eventBody(decisionEvent(decisionID1, 1, "acme", "resume", "")), true, decisionID2, 0, suspended)
	resume3 := eventBody(decisionEvent(decisionID3, 3, "acme", "resume", ""))
	git.down = 2
	step("resume, sequence 3, while Git is down", ready, resume3, false, decisionID2, 0, suspended)
	step("resume, sequence 3, while Git is down, again", ready, resume3, false, decisionID2, 0, suspended)
	step("resume, sequence 3, when Git is back", ready, resume3, true, decisionID2+","+decisionID3, 0, resumed)

	ce := decisionEvent(decisionID4, 4, "acme", "overage-stop", "2026-11-01T04:00:00+04:00")
	refusal := func(name string, body []byte, n int) {
		t.Helper()
		step(name, ready, body, true, decisionID2+","+decisionID3, n, resumed)
	}
	other := ce
	other.Type = "io.openova.catalyst.entitlement.other.v1"
	refusal("an event of another type", eventBody(other), 1)
	refusal("not a CloudEvent", []byte(`{"id":"`+decisionID4+`"}`), 2)
	noData := ce
	noData.Data = json.RawMessage(`"suspend acme"`)
	refusal("data that is not the decision", eventBody(noData), 3)
	otherID := ce
	otherID.ID = "01JCE0R6N00000000000000005"
	refusal("an id that is not the decisionId", eventBody(otherID), 4)
	otherOrg := ce
	otherOrg.Subject = "beta"
	refusal("a subject that is not the organization", eventBody(otherOrg), 5)
	refusal("an until that is not RFC 3339", eventBody(decisionEvent(decisionID4, 4, "acme", "overage-stop", "1 November 2026")), 6)
	refusal("an overage stop without until", eventBody(decisionEvent(decisionID4, 4, "acme", "overage-stop", "")), 7)
	refusal("a decision the contract does not name", eventBody(decisionEvent(decisionID4, 4, "acme", "delete", "")), 8)
	refusal("an Organization with no file and no live object", eventBody(decisionEvent(decisionID4, 4, "ghost", "suspend", "")), 9)
	step("not a CloudEvent while the Organizations are not adopted", notReady, []byte(`{"id":"`+decisionID4+`"}`), true, decisionID2+","+decisionID3, 10, resumed)
	if !strings.HasPrefix(refusals[0], decisionID4+": ") || !strings.HasPrefix(refusals[8], decisionID4+": ") {
		t.Fatalf("refusals %q; want each to name the event %s", refusals, decisionID4)
	}
	step("overage-stop, sequence 4", ready, eventBody(ce), true, decisionID2+","+decisionID3+","+decisionID4, 10, stopped)
	for _, c := range f.Commits() {
		if !strings.Contains(c.Message, "\nRequested-Via: event\n") || c.Author != c.Committer {
			t.Fatalf("commit %q by %+v; want the robot's, Via event", c.Message, c.Author)
		}
	}
}

// TestConsumeEntitlementDecisions: on the stream, one decision published
// twice and an older decision after it give one commit, which holds the
// newer decision's fields; the first event stays unacknowledged and is
// delivered again while Git cannot be reached, and every event is
// acknowledged once the commit is on the branch.
func TestConsumeEntitlementDecisions(t *testing.T) {
	url := startJetStream(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, _ := jetstream.New(nc)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// No Nats-Msg-Id: the stream keeps both copies of the decision, as it
	// does for two deliveries of the relay more than its window apart.
	for _, body := range [][]byte{
		eventBody(decisionEvent(decisionID2, 2, "acme", "suspend", "")),
		eventBody(decisionEvent(decisionID2, 2, "acme", "suspend", "")),
		eventBody(decisionEvent(decisionID1, 1, "acme", "resume", "")),
	} {
		if _, err := js.Publish(ctx, "catalyst.entitlement.decision.v1", body); err != nil {
			t.Fatal(err)
		}
	}
	f, _, d := newTest(t)
	putOrgFile(t, f, organization("acme"))
	git := &gitDown{flux: f, down: 3}
	d.Git = git
	done := make(chan error, 1)
	go func() {
		done <- ConsumeEntitlementDecisions(ctx, js, func(context.Context) (Deps, error) { return d, nil },
			slog.New(slog.NewTextHandler(io.Discard, nil)), nil, 100*time.Millisecond)
	}()
	for {
		info, err := js.Consumer(ctx, "CATALYST_ORG", "catalyst-api-entitlement")
		if err == nil && info.CachedInfo().AckFloor.Stream == 3 {
			// Acknowledged: the first after three deliveries that Git
			// refused, all three with the one commit on the branch.
			if got, left := strings.Join(decisionTrailers(f), ","), git.left(); got != decisionID2 || left != 0 || info.CachedInfo().NumAckPending != 0 {
				t.Fatalf("acknowledged with commits %q and %d refusals of Git left", got, left)
			}
			want := "suspended=true|reason=invoice 7 is overdue|until=|stop-reason=|id=" + decisionID2 + "|seq=2|suspend-actor=" + decisionSource + "|overage-actor="
			if got := orgState(t, f); got != want {
				t.Fatalf("the file of acme holds\n%s\nwant\n%s", got, want)
			}
			// Durable, of the one subject, each decision acknowledged on its
			// own, one in flight, delivered again for ever.
			if c := info.CachedInfo().Config; c.Durable != "catalyst-api-entitlement" || c.FilterSubject != "catalyst.entitlement.decision.v1" ||
				c.AckPolicy != jetstream.AckExplicitPolicy || c.MaxAckPending != 1 || c.MaxDeliver != -1 {
				t.Fatalf("the consumer's configuration %+v", c)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the events were not acknowledged: %v; commits %q, %d refusals of Git left", err, decisionTrailers(f), git.left())
		case <-time.After(50 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("ConsumeEntitlementDecisions ended with %v, want context.Canceled", err)
	}
}
