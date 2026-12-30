package observe

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openova-io/openova/core/controllers/pkg/serving"
)

// viaListener sends every probe, whatever gateway address it names, to one
// loopback listener through the production prober.
type viaListener struct{ addr string }

func (v viaListener) Probe(ctx context.Context, p serving.Probe) (int, error) {
	p.Addr = v.addr
	return (serving.HTTPProber{}).Probe(ctx, p)
}

// silentGateway takes every connection and never answers on it.
func silentGateway(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan []net.Conn, 1)
	go func() {
		var conns []net.Conn
		for {
			c, err := l.Accept()
			if err != nil {
				held <- conns
				return
			}
			conns = append(conns, c)
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		for _, c := range <-held {
			_ = c.Close()
		}
	})
	return l.Addr().String()
}

// secondRoute is one more HTTPRoute of the member servingObserver holds.
func secondRoute(name string) runtime.Object {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
		"metadata": map[string]interface{}{"name": name, "namespace": "acme",
			"labels": map[string]interface{}{"helm.toolkit.fluxcd.io/name": "wp-mgmt-b"}},
		"spec": map[string]interface{}{"hostnames": []interface{}{name + ".acme.example"},
			"parentRefs": []interface{}{map[string]interface{}{"name": "cilium-gateway", "namespace": "kube-system"}}},
	}}
}

// A gateway that takes the connection and never answers holds each probe until
// its limit, and a member with several routes adds the probes up. The region
// still answers with a reason inside the budget the asking side outwaits.
func TestServingHandler_AGatewayThatNeverAnswersGetsAReasonWithinTheBudget(t *testing.T) {
	t.Parallel()
	o, _ := servingObserver(200, secondRoute("wp-api"), secondRoute("wp-files"))
	o.Prober = viaListener{silentGateway(t)}
	start := time.Now()
	code, m := getServing(t, o, http.MethodGet, "namespace=acme&app=wp&helmRelease=acme/wp-mgmt-b")
	took := time.Since(start)
	if took >= serving.AskTimeout-time.Second {
		t.Errorf("the answer took %s, the asking side stops waiting at %s", took, serving.AskTimeout)
	}
	msg, _ := m["message"].(string)
	if code != http.StatusOK || m["reason"] != serving.ReasonEndpointNotServing || !strings.Contains(msg, "https://wp") {
		t.Errorf("code=%d body=%v, want 200 with %s and the address that never answered", code, m, serving.ReasonEndpointNotServing)
	}
}

// firstThenHeld gives its first probe the answer (code, err) and holds every
// later one until the caller's time is over.
type firstThenHeld struct {
	code  int
	err   error
	first string
}

func (f *firstThenHeld) Probe(ctx context.Context, p serving.Probe) (int, error) {
	if f.first == "" {
		f.first = p.Host
		return f.code, f.err
	}
	<-ctx.Done()
	return 0, ctx.Err()
}

// The answer of GET /v1/serving names every route that was not checked when the
// time ran out: the one that was cut off, those never started, and those of the
// member's next release. It does so too beside a finding that outranks them.
func TestServingHandler_TheAnswerNamesEveryRouteItDidNotCheck(t *testing.T) {
	t.Parallel()
	member, _ := servingObserver(200)
	for _, c := range []struct {
		name           string
		prober         *firstThenHeld
		status, reason string
	}{
		{"first route serves", &firstThenHeld{code: 200}, "Unknown", serving.ReasonServingProbeUnverifiable},
		{"first route fails", &firstThenHeld{code: 503}, "False", serving.ReasonEndpointNotServing},
		{"first route has no way to the gateway", &firstThenHeld{err: &serving.UnreachableError{Addr: "192.0.2.11:443", Err: errors.New("refused")}},
			"Unknown", serving.ReasonGatewayUnreachable},
	} {
		next := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
			"metadata": map[string]interface{}{"name": "wp-next", "namespace": "acme",
				"labels": map[string]interface{}{LabelApp: "wp", LabelRegion: member.Region}},
			"spec": map[string]interface{}{"targetNamespace": "acme"},
		}}
		nextRoute := secondRoute("wp-next").(*unstructured.Unstructured)
		nextRoute.SetLabels(map[string]string{"helm.toolkit.fluxcd.io/name": "wp-next"})
		o, _ := servingObserver(200, secondRoute("wp-api"), secondRoute("wp-files"), next, nextRoute)
		o.Prober = c.prober
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		rr := httptest.NewRecorder()
		ServingHandler(o).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/serving?namespace=acme&app=wp", nil).WithContext(ctx))
		cancel()
		var got ServingResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %v in %q", c.name, err, rr.Body.String())
		}
		if got.Status != c.status || got.Reason != c.reason {
			t.Errorf("%s: %+v, want %s/%s", c.name, got.Verdict, c.status, c.reason)
		}
		said := map[string]bool{}
		for _, w := range strings.Fields(got.Message) {
			said[strings.TrimRight(w, ",;")] = true
		}
		// The first label of a route's host is the route's name.
		checked, _, _ := strings.Cut(c.prober.first, ".")
		for _, rt := range []string{"wp", "wp-api", "wp-files", "wp-next"} {
			if want := rt != checked; said["acme/"+rt] != want {
				t.Errorf("%s: route %s named as not checked = %v, want %v in %q", c.name, rt, said["acme/"+rt], want, got.Message)
			}
		}
	}
}
