package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// prdFake answers kubectl for checks PRD-G03 and PRD-G04: the Services of model-serving, the route
// kinds, the routes, the HelmReleases; the dial Pods go to the fake of check_policy_dials_test.go,
// whose outcome for the Service is set by the namespace that dials (default or model-gateway).
type prdFake struct {
	dial                         *dialFake
	services, kinds, routes, hrs string
	outside, meter               string
	gone                         []string // <namespace>/<name> of every Pod the check waited for until it was gone
	goneErr                      error    // the error of that wait
}

const prdBGE = "bge-bp-bge.model-serving.svc.cluster.local:7997"

func (f *prdFake) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	switch a := strings.Join(args, " "); {
	case a == "get services -n model-serving -o json":
		return []byte(f.services), nil
	case strings.HasPrefix(a, "api-resources --api-group=gateway.networking.k8s.io "):
		return []byte(f.kinds), nil
	case a == "get httproutes.gateway.networking.k8s.io,ingresses.networking.k8s.io -A -o json":
		return []byte(f.routes), nil
	case a == "get helmreleases.helm.toolkit.fluxcd.io -A -o json":
		return []byte(f.hrs), nil
	case len(args) > 4 && args[2] == "wait" && args[3] == "--for=delete":
		f.gone = append(f.gone, args[1]+"/"+strings.TrimPrefix(args[4], "pod/"))
		return nil, f.goneErr
	case len(args) > 2 && args[2] == "exec":
		f.dial.answers[prdBGE] = map[bool]string{true: f.meter, false: f.outside}[args[1] == modelNS]
	}
	return f.dial.kubectl(r, ctx, stdin, args...)
}

const (
	prdSvcs  = `{"items": [{"kind": "Service", "metadata": {"name": "bge-bp-bge", "namespace": "model-serving", "annotations": {"meta.helm.sh/release-name": "bge"}}, "spec": {"ports": [{"port": 7997, "protocol": "TCP"}]}}]}`
	prdKinds = "gateways.gateway.networking.k8s.io\nhttproutes.gateway.networking.k8s.io\n"
	// An HTTPRoute to a Service of its own namespace and to two backends of model-serving that are
	// no Service (another kind, another group), and an Ingress of namespace default whose backend
	// has the name of the model Service but is in default: none names a Service of model-serving.
	prdRoutes = `{"kind": "HTTPRoute", "metadata": {"name": "console", "namespace": "catalyst-system"}, "spec": {"rules": [{"backendRefs": [{"name": "catalyst-ui", "port": 80},
		{"kind": "InferencePool", "name": "bge", "namespace": "model-serving"}, {"group": "multicluster.x-k8s.io", "name": "bge-bp-bge", "namespace": "model-serving"}]}]}},
		{"kind": "Ingress", "metadata": {"name": "x", "namespace": "default"}, "spec": {"defaultBackend": {"service": {"name": "bge-bp-bge"}}}}`
)

func TestPrdG03(t *testing.T) {
	mirror := `{"type": "RequestMirror", "requestMirror": {"backendRef": {"name": "bge-bp-bge", "namespace": "model-serving", "port": 7997}}}`
	route := func(name, rule string) string {
		return prdRoutes + `, {"kind": "HTTPRoute", "metadata": {"name": "` + name + `", "namespace": "ai"}, "spec": {"rules": [` + rule + `]}}`
	}
	ingress := func(name, spec string) string {
		return prdRoutes + `, {"kind": "Ingress", "metadata": {"name": "` + name + `", "namespace": "model-serving"}, "spec": ` + spec + `}`
	}
	idle := func(f *prdFake) { f.dial.ready = map[string]int{prdServingNS + "/bge-bp-bge": 0} }
	stuck := func(f *prdFake) { f.goneErr = errors.New("timed out waiting for the condition") }
	for name, c := range map[string]struct {
		services, kinds, routes, outside, meter string
		set                                     func(f *prdFake)
		want                                    string
	}{
		"private":             {prdSvcs, prdKinds, prdRoutes, DialTimedOut, DialConnected, nil, ""},
		"a route":             {prdSvcs, prdKinds, route("direct", `{"backendRefs": [{"kind": "Service", "name": "bge-bp-bge", "namespace": "model-serving", "port": 7997}]}`), DialTimedOut, DialConnected, nil, "HTTPRoute ai/direct -> bge-bp-bge"},
		"a mirrored route":    {prdSvcs, prdKinds, route("leak", `{"filters": [`+mirror+`]}`), DialTimedOut, DialConnected, nil, "HTTPRoute ai/leak -> bge-bp-bge"},
		"a mirrored backend":  {prdSvcs, prdKinds, route("tap", `{"backendRefs": [{"name": "proxy", "port": 80, "filters": [`+mirror+`]}]}`), DialTimedOut, DialConnected, nil, "HTTPRoute ai/tap -> bge-bp-bge"},
		"an Ingress":          {prdSvcs, prdKinds, ingress("in", `{"rules": [{"http": {"paths": [{"backend": {"service": {"name": "bge-bp-bge"}}}]}}]}`), DialTimedOut, DialConnected, nil, "Ingress model-serving/in -> bge-bp-bge"},
		"an Ingress default":  {prdSvcs, prdKinds, ingress("def", `{"defaultBackend": {"service": {"name": "bge-bp-bge"}}}`), DialTimedOut, DialConnected, nil, "Ingress model-serving/def -> bge-bp-bge"},
		"open outside":        {prdSvcs, prdKinds, prdRoutes, DialConnected, DialConnected, nil, "want deny; the dial of " + prdBGE + " connected"},
		"meter denied":        {prdSvcs, prdKinds, prdRoutes, DialTimedOut, DialTimedOut, nil, "want allow; the dial of " + prdBGE + " timed-out"},
		"no ready endpoint":   {prdSvcs, prdKinds, prdRoutes, DialTimedOut, DialConnected, idle, "the Service model-serving/bge-bp-bge has no ready endpoint"},
		"a dial Pod not gone": {prdSvcs, prdKinds, prdRoutes, DialTimedOut, DialConnected, stuck, "is not gone: timed out waiting for the condition"},
		"no Service":          {`{"items": []}`, prdKinds, prdRoutes, DialTimedOut, DialConnected, nil, "no region has a Service in namespace model-serving"},
		"no HTTPRoute":        {prdSvcs, "gateways.gateway.networking.k8s.io\n", prdRoutes, DialTimedOut, DialConnected, nil, "serves no httproutes.gateway.networking.k8s.io"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &prdFake{dial: &dialFake{t: t, answers: map[string]string{dialControlHost + ":53": DialConnected}},
				services: c.services, kinds: c.kinds, routes: `{"items": [` + c.routes + `]}`, outside: c.outside, meter: c.meter}
			if c.set != nil {
				c.set(f)
			}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(prdG03ID, StateExpectedFail)}}, []Check{prdServingCheck{kubectl: f.kubectl}}, cc, true)
			res := r.run.Checks[0]
			if (c.want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, c.want) {
				t.Errorf("status %s, reason %q; want a reason that holds %q (empty: PASS); failed steps %v", res.Status, res.Reason, c.want, failedSteps(r))
			}
			if p := strings.Join(f.dial.created, " "); p != strings.Join(f.dial.deleted, " ") || f.goneErr == nil && p != strings.Join(f.gone, " ") {
				t.Errorf("Pods created %v, deleted %v, waited for until gone %v", f.dial.created, f.dial.deleted, f.gone)
			}
			meters := 0
			for _, p := range f.dial.created {
				if strings.HasPrefix(p, modelNS+"/") && strings.Contains(f.dial.labels[p], ","+modelMeterLabel) {
					meters++
				}
			}
			if c.want == "" && (len(r.run.Steps) != 12 || len(f.dial.created) != 4 || meters != 2) {
				t.Errorf("want per region 6 steps (Services, routes, Pods, deny, allow, delete) and a Pod with the meter's label; got %d steps, Pods %v, labels %v", len(r.run.Steps), f.dial.created, f.dial.labels)
			}
		})
	}
}

func TestPrdG04(t *testing.T) {
	hr := func(values string) string {
		return `{"items": [{"metadata": {"name": "bp-bge", "namespace": "flux-system"}, "spec": {"targetNamespace": "model-serving", "chart": {"spec": {"chart": "bp-bge"}}, "values": ` + values + `}}]}`
	}
	dims := `{"embedding": {"dimensions": 384}}`
	// The meter's entry of the request; a field left empty is that of an ok, published entry of the
	// token's Organization for embed-default.
	type meterEntry struct {
		org, eventOrg, subject, status, alias, resource string
		unpublished                                     bool
	}
	or := func(v, d string) string { // v, or d when v is empty
		if v == "" {
			return d
		}
		return v
	}
	for name, c := range map[string]struct {
		owner  string
		length int
		hrs    string
		entry  meterEntry
		want   string
	}{
		"served":              {"embedding", 384, hr(dims), meterEntry{}, ""},
		"outside":             {"simulation", 384, hr(dims), meterEntry{}, `owned_by "simulation", want embedding`},
		"short vector":        {"embedding", 383, hr(dims), meterEntry{}, "the vector has 383 numbers, the release declares 384"},
		"no dimensions":       {"embedding", 384, hr(`{}`), meterEntry{}, "declares embedding.dimensions <nil>, not a whole number"},
		"no release":          {"embedding", 384, `{"items": []}`, meterEntry{}, "0 HelmReleases of bp-bge target namespace model-serving, want exactly 1"},
		"failed":              {"embedding", 384, hr(dims), meterEntry{status: "error"}, `the entry has status "error" and published true`},
		"unpublished":         {"embedding", 384, hr(dims), meterEntry{unpublished: true}, `the entry has status "ok" and published false`},
		"another payer":       {"embedding", 384, hr(dims), meterEntry{org: "acme"}, `the entry names Organization "acme", the event "conformance"`},
		"another event payer": {"embedding", 384, hr(dims), meterEntry{eventOrg: "acme"}, `the entry names Organization "conformance", the event "acme"`},
		"another subject":     {"embedding", 384, hr(dims), meterEntry{subject: "acme"}, `the event "conformance", its subject "acme"`},
		"another alias":       {"embedding", 384, hr(dims), meterEntry{alias: "chat-default"}, `the entry names alias "chat-default", the event resource.id "embed-default"`},
		"another resource":    {"embedding", 384, hr(dims), meterEntry{resource: "chat-default"}, `the entry names alias "embed-default", the event resource.id "chat-default"`},
	} {
		t.Run(name, func(t *testing.T) {
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("X-Request-Id", req.Header.Get("X-Request-Id"))
				if req.Header.Get("Authorization") != "Bearer token" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch req.URL.Path {
				case "/v1/models":
					_, _ = io.WriteString(w, `{"data": [{"id": "embed-default", "owned_by": "`+c.owner+`"}]}`)
				case "/v1/embeddings":
					v := strings.TrimSuffix(strings.Repeat("0.5,", c.length), ",")
					_, _ = io.WriteString(w, `{"data": [{"index": 0, "embedding": [`+v+`]}]}`)
				default:
					http.NotFound(w, req)
				}
			}))
			defer gw.Close()
			meter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				id := strings.TrimPrefix(req.URL.Path, "/internal/events/")
				e := c.entry
				_ = json.NewEncoder(w).Encode(map[string]any{"requestId": id, "organization": or(e.org, aipG07Org), "alias": or(e.alias, prdEmbedAlias), "status": or(e.status, "ok"),
					"published": !e.unpublished, "event": map[string]any{"subject": or(e.subject, aipG07Org),
						"data": map[string]any{"organization": or(e.eventOrg, aipG07Org), "resource": map[string]any{"id": or(e.resource, prdEmbedAlias)}}}})
			}))
			defer meter.Close()
			s := &modelSession{client: modelcontract.Client{BaseURL: gw.URL + "/v1", Token: "token"}, meters: []string{meter.URL}}
			f := &prdFake{hrs: c.hrs}
			got, n := []string{}, 0
			step := func(name string, fn func(ev Evidence) error) bool {
				n++
				err := fn(Evidence{})
				if err != nil {
					got = append(got, err.Error())
				}
				return err == nil
			}
			prdEmbedding{kubectl: f.kubectl}.steps(context.Background(), &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}, s, step)
			if all := strings.Join(got, "; "); (c.want == "") != (all == "") || !strings.Contains(all, c.want) || (c.want == "" && n != 4) {
				t.Errorf("%d steps, failures %q; want a failure that holds %q (empty: 4 steps, none failed)", n, all, c.want)
			}
		})
	}
}
