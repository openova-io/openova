package transition

import (
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/serving"
)

// moveToB is a planned move a -> b whose target reports the given Serving.
func moveToB(t *testing.T, s Tri, reason string) (*world, Group) {
	t.Helper()
	m := Member{Name: "dr-wp", Namespace: "acme", App: "wp", Stateful: true, Regions: []string{"a", "b"}}
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	g, errs := Groups([]Member{m})
	if len(errs) > 0 || len(g) != 1 {
		t.Fatalf("groups: %v %v", g, errs)
	}
	w.live["acme/wp"]["b"].Serving, w.live["acme/wp"]["b"].ServingReason = s, reason
	w.setDesired("b")
	return w, g[0]
}

func trafficOn(t *testing.T, rec *Record) Activity {
	t.Helper()
	if rec == nil {
		t.Fatal("the move left no record")
	}
	for _, a := range rec.Activity {
		if strings.HasPrefix(a.ID, PhaseTrafficOn) {
			return a
		}
	}
	t.Fatalf("no %s entry in %+v", PhaseTrafficOn, rec.Activity)
	return Activity{}
}

// TestTrafficOn_WaitsForAReachableGateway: a target whose gateway accepts no
// connection cannot take traffic. The phase waits, and goes on once the gateway
// answers and the application serves.
func TestTrafficOn_WaitsForAReachableGateway(t *testing.T) {
	w, g := moveToB(t, Unknown, serving.ReasonGatewayUnreachable)
	res, rec := w.run(g, nil, policy, 15)
	if res.Outcome != OutcomeTransitioning {
		t.Fatalf("gateway unreachable: outcome %s (%s), want %s", res.Outcome, res.Message, OutcomeTransitioning)
	}
	if a := trafficOn(t, rec); a.State != StateRunning || !strings.Contains(a.Message, "no connection to the gateway in b") {
		t.Fatalf("gateway unreachable: %+v, want a running step that names the gateway", a)
	}

	w.live["acme/wp"]["b"].Serving, w.live["acme/wp"]["b"].ServingReason = True, serving.ReasonServing
	res, rec = w.run(g, rec, policy, 5)
	if res.Outcome != OutcomeConverged {
		t.Fatalf("gateway answers: outcome %s (%s), want %s", res.Outcome, res.Message, OutcomeConverged)
	}
	if a := trafficOn(t, rec); a.State != StateSucceeded || a.Message != "serving in b" {
		t.Fatalf("gateway answers: %+v, want succeeded", a)
	}
}

// TestTrafficOn_AGatewayThatNeverAnswersEndsAtThePhaseTimeout: the wait has the
// bound of every phase, and a gateway that comes back later still ends the move.
func TestTrafficOn_AGatewayThatNeverAnswersEndsAtThePhaseTimeout(t *testing.T) {
	w, g := moveToB(t, Unknown, serving.ReasonGatewayUnreachable)
	res, rec := w.run(g, nil, policy, 60)
	if res.Outcome != OutcomeFailed {
		t.Fatalf("outcome %s (%s), want %s", res.Outcome, res.Message, OutcomeFailed)
	}
	if a := trafficOn(t, rec); a.State != StateFailed || !strings.Contains(a.Message, "not reached within "+policy.PhaseTimeout.String()) || !strings.Contains(a.Message, "no connection to the gateway in b") {
		t.Fatalf("%+v, want failed at the phase timeout with its cause", a)
	}

	w.live["acme/wp"]["b"].Serving, w.live["acme/wp"]["b"].ServingReason = True, serving.ReasonServing
	if res, _ = w.run(g, rec, policy, 5); res.Outcome != OutcomeConverged {
		t.Fatalf("gateway answers after the timeout: outcome %s (%s), want %s", res.Outcome, res.Message, OutcomeConverged)
	}
}

// TestTrafficOn_OtherUnknownsDoNotHoldTheMove: only the writer region holds the
// Application and not every Application declares a probe, so an Unknown that says
// nothing about the gateway passes.
func TestTrafficOn_OtherUnknownsDoNotHoldTheMove(t *testing.T) {
	for _, reason := range []string{"", serving.ReasonNoFunctionalProbe, serving.ReasonServingProbeUnverifiable, serving.ReasonSynchronousStandbyUnobserved} {
		t.Run("reason "+reason, func(t *testing.T) {
			w, g := moveToB(t, Unknown, reason)
			res, rec := w.run(g, nil, policy, 15)
			if res.Outcome != OutcomeConverged {
				t.Fatalf("outcome %s (%s), want %s", res.Outcome, res.Message, OutcomeConverged)
			}
			if a := trafficOn(t, rec); a.State != StateSucceeded || !strings.Contains(a.Message, "Serving not observable") {
				t.Fatalf("%+v, want succeeded as not observable", a)
			}
		})
	}
}
