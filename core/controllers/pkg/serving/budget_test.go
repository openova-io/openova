package serving

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
)

// The asking side outwaits the answering side, and one whole probe fits into
// the answer with time left for the lookup of a synchronous standby (2 s).
func TestBudget_TheAskingSideOutwaitsTheAnsweringSide(t *testing.T) {
	if AnswerBudget < probeBudget+2*time.Second {
		t.Errorf("AnswerBudget %s does not hold one probe of %s and what follows it", AnswerBudget, probeBudget)
	}
	if AskTimeout <= AnswerBudget {
		t.Errorf("AskTimeout %s must be longer than AnswerBudget %s", AskTimeout, AnswerBudget)
	}
	if AskConnectTimeout > 3*time.Second {
		t.Errorf("AskConnectTimeout %s: a region that is down must be known quickly", AskConnectTimeout)
	}
}

// firstOnly answers its first probe and holds every later one until the
// caller's time is over; its error is the one of a gateway that took no
// connection, which is what a probe cut off while connecting reports.
type firstOnly struct{ calls int }

func (f *firstOnly) Probe(ctx context.Context, p Probe) (int, error) {
	f.calls++
	if f.calls == 1 {
		return http.StatusOK, nil
	}
	<-ctx.Done()
	return 0, &UnreachableError{Addr: p.Addr, Err: ctx.Err()}
}

// A probe the caller's deadline cut off judges neither the application nor the
// gateway: the route is Unknown and named, a route checked before keeps its
// verdict, and no further probe starts.
func TestProbeRoutes_WhenTheTimeRunsOutTheUncheckedRoutesAreNamed(t *testing.T) {
	names := []string{"one", "two", "three", "four"}
	objs := []runtime.Object{gatewayService("kube-system", "cilium-gateway-cilium-gateway", map[string]interface{}{"port": int64(443)})}
	for _, n := range names {
		objs = append(objs, route("acme", n, map[string]interface{}{"helm.toolkit.fluxcd.io/name": "wp"}, []interface{}{n + ".acme.example"}, mainGateway))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	p := &firstOnly{}
	vs := ProbeRoutes(ctx, newDyn(objs...), p, "acme", "wp", "/")
	if len(vs) != 3 || p.calls != 2 {
		t.Fatalf("%d verdicts after %d probes: %+v, want 3 after 2", len(vs), p.calls, vs)
	}
	if vs[0].Status != "True" {
		t.Errorf("the route checked in time = %+v, want True", vs[0])
	}
	var said string
	for _, v := range vs[1:] {
		if v.Status != "Unknown" || v.Reason != ReasonServingProbeUnverifiable {
			t.Errorf("a route that was cut off = %+v, want Unknown/%s", v, ReasonServingProbeUnverifiable)
		}
		said += v.Message + "\n"
	}
	named := 0
	for _, n := range names {
		if strings.Contains(said, "acme/"+n) {
			named++
		}
	}
	if named != 3 {
		t.Errorf("%d of the 3 routes that were not checked are named in:\n%s", named, said)
	}
}
