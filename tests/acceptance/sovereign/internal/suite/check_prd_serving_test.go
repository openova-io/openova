package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// prdFake answers kubectl for checks PRD-G03 and PRD-G04: the Services of model-serving, the route
// kinds, the routes (only to the list of kinds named by list), the HelmReleases; the dial Pods go to
// the fake of check_policy_dials_test.go, whose outcome for each port of the model Service is set by
// the namespace that dials (default or model-gateway).
type prdFake struct {
	dial                               *dialFake
	services, kinds, list, routes, hrs string
	outside, meter                     string   // the outcome of a dial from default and from model-gateway, at every port
	open                               int      // a port that a dial from default connects to as well (0: none)
	log                                []string // "delete <namespace>/<name>" and "gone <namespace>/<name>", in order
	goneErr                            error    // the error of the wait until a Pod is gone
}

const (
	prdBGEHost = "bge-bp-bge.model-serving.svc.cluster.local"
	prdList    = "httproutes.gateway.networking.k8s.io,ingresses.networking.k8s.io"
)

func (f *prdFake) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	switch a := strings.Join(args, " "); {
	case a == "get services -n model-serving -o json":
		return []byte(f.services), nil
	case strings.HasPrefix(a, "api-resources --api-group=gateway.networking.k8s.io "):
		return []byte(f.kinds), nil
	case a == "get "+f.list+" -A -o json":
		return []byte(f.routes), nil
	case a == "get helmreleases.helm.toolkit.fluxcd.io -A -o json":
		return []byte(f.hrs), nil
	case len(args) > 4 && args[2] == "wait" && args[3] == "--for=delete":
		f.log = append(f.log, "gone "+args[1]+"/"+strings.TrimPrefix(args[4], "pod/"))
		return nil, f.goneErr
	case len(args) > 4 && args[2] == "delete":
		f.log = append(f.log, "delete "+args[1]+"/"+args[4])
	case len(args) > 2 && args[2] == "exec":
		for _, port := range []int{7997, 8080} {
			o := f.outside
			if args[1] == modelNS {
				o = f.meter
			} else if port == f.open {
				o = DialConnected
			}
			f.dial.answers[fmt.Sprintf("%s:%d", prdBGEHost, port)] = o
		}
	}
	return f.dial.kubectl(r, ctx, stdin, args...)
}

// prdSvc is the Service of bp-bge in model-serving with spec and status added to its own: two TCP
// ports (the second without a protocol, which is TCP) and one UDP port, which is not dialed.
func prdSvc(spec, status string) string {
	return `{"items": [{"kind": "Service", "metadata": {"name": "bge-bp-bge", "namespace": "model-serving", "annotations": {"meta.helm.sh/release-name": "bge"}},
		"spec": {` + spec + `"ports": [{"port": 7997, "protocol": "TCP"}, {"port": 9000, "protocol": "UDP"}, {"port": 8080}]}, "status": {` + status + `}}]}`
}

const (
	prdKinds = "gateways.gateway.networking.k8s.io\nhttproutes.gateway.networking.k8s.io\n"
	// Every route kind that a Sovereign may serve, and a kind of the group that is no route.
	prdAllKinds = "gateways.gateway.networking.k8s.io\ngrpcroutes.gateway.networking.k8s.io\nhttproutes.gateway.networking.k8s.io\n" +
		"referencegrants.gateway.networking.k8s.io\ntlsroutes.gateway.networking.k8s.io\n"
	prdAllList = "grpcroutes.gateway.networking.k8s.io,httproutes.gateway.networking.k8s.io,tlsroutes.gateway.networking.k8s.io,ingresses.networking.k8s.io"
	// An HTTPRoute to a Service of its own namespace and to two backends of model-serving that are
	// no Service (another kind, another group), and an Ingress of namespace default whose backend
	// has the name of the model Service but is in default: none names a Service of model-serving.
	prdRoutes = `{"kind": "HTTPRoute", "metadata": {"name": "console", "namespace": "catalyst-system"}, "spec": {"rules": [{"backendRefs": [{"name": "catalyst-ui", "port": 80},
		{"kind": "InferencePool", "name": "bge", "namespace": "model-serving"}, {"group": "multicluster.x-k8s.io", "name": "bge-bp-bge", "namespace": "model-serving"}]}]}},
		{"kind": "Ingress", "metadata": {"name": "x", "namespace": "default"}, "spec": {"defaultBackend": {"service": {"name": "bge-bp-bge"}}}}`
)

func TestPrdG03(t *testing.T) {
	svc := prdSvc(`"type": "ClusterIP", "externalIPs": [], `, `"loadBalancer": {}`)
	mirror := `{"type": "RequestMirror", "requestMirror": {"backendRef": {"name": "bge-bp-bge", "namespace": "model-serving", "port": 7997}}}`
	route := func(kind, name, rule string) string {
		return prdRoutes + `, {"kind": "` + kind + `", "metadata": {"name": "` + name + `", "namespace": "ai"}, "spec": {"rules": [` + rule + `]}}`
	}
	ingress := func(name, spec string) string {
		return prdRoutes + `, {"kind": "Ingress", "metadata": {"name": "` + name + `", "namespace": "model-serving"}, "spec": ` + spec + `}`
	}
	idle := func(f *prdFake) { f.dial.ready = map[string]int{prdServingNS + "/bge-bp-bge": 0} }
	stuck := func(f *prdFake) { f.goneErr = errors.New("timed out waiting for the condition") }
	every := func(f *prdFake) { f.kinds, f.list = prdAllKinds, prdAllList }
	direct := `{"backendRefs": [{"kind": "Service", "name": "bge-bp-bge", "namespace": "model-serving", "port": 7997}]}`
	for name, c := range map[string]struct {
		services, routes, outside, meter string
		set                              func(f *prdFake)
		want                             string
	}{
		"private":                   {svc, prdRoutes, DialTimedOut, DialConnected, nil, ""},
		"private, every route kind": {svc, route("GRPCRoute", "own", `{"backendRefs": [{"name": "grpc-own", "port": 9000}]}`), DialTimedOut, DialConnected, every, ""},
		"a route":                   {svc, route("HTTPRoute", "direct", direct), DialTimedOut, DialConnected, nil, "HTTPRoute ai/direct -> bge-bp-bge"},
		"a GRPC route":              {svc, route("GRPCRoute", "grpc", direct), DialTimedOut, DialConnected, every, "GRPCRoute ai/grpc -> bge-bp-bge"},
		"a TLS route":               {svc, route("TLSRoute", "tls", `{"backendRefs": [{"name": "bge-bp-bge", "namespace": "model-serving", "port": 7997}]}`), DialTimedOut, DialConnected, every, "TLSRoute ai/tls -> bge-bp-bge"},
		"a mirrored route":          {svc, route("HTTPRoute", "leak", `{"filters": [`+mirror+`]}`), DialTimedOut, DialConnected, nil, "HTTPRoute ai/leak -> bge-bp-bge"},
		"a mirrored backend":        {svc, route("HTTPRoute", "tap", `{"backendRefs": [{"name": "proxy", "port": 80, "filters": [`+mirror+`]}]}`), DialTimedOut, DialConnected, nil, "HTTPRoute ai/tap -> bge-bp-bge"},
		"a mirrored GRPC backend":   {svc, route("GRPCRoute", "gtap", `{"backendRefs": [{"name": "proxy", "port": 80, "filters": [`+mirror+`]}]}`), DialTimedOut, DialConnected, every, "GRPCRoute ai/gtap -> bge-bp-bge"},
		"an Ingress":                {svc, ingress("in", `{"rules": [{"http": {"paths": [{"backend": {"service": {"name": "bge-bp-bge"}}}]}}]}`), DialTimedOut, DialConnected, nil, "Ingress model-serving/in -> bge-bp-bge"},
		"an Ingress default":        {svc, ingress("def", `{"defaultBackend": {"service": {"name": "bge-bp-bge"}}}`), DialTimedOut, DialConnected, nil, "Ingress model-serving/def -> bge-bp-bge"},
		"a load balancer":           {prdSvc(`"type": "LoadBalancer", `, ""), prdRoutes, DialTimedOut, DialConnected, nil, "reachable from outside the cluster: bge-bp-bge (type LoadBalancer)"},
		"a node port":               {prdSvc(`"type": "NodePort", `, ""), prdRoutes, DialTimedOut, DialConnected, nil, "reachable from outside the cluster: bge-bp-bge (type NodePort)"},
		"an external IP":            {prdSvc(`"externalIPs": ["203.0.113.7"], `, ""), prdRoutes, DialTimedOut, DialConnected, nil, "reachable from outside the cluster: bge-bp-bge (externalIPs [203.0.113.7])"},
		"a load balancer address":   {prdSvc("", `"loadBalancer": {"ingress": [{"ip": "203.0.113.8"}]}`), prdRoutes, DialTimedOut, DialConnected, nil, "reachable from outside the cluster: bge-bp-bge (load balancer address 203.0.113.8)"},
		"open outside":              {svc, prdRoutes, DialConnected, DialConnected, nil, "want deny; the dial of " + prdBGEHost + ":7997 connected"},
		"second port open outside":  {svc, prdRoutes, DialTimedOut, DialConnected, func(f *prdFake) { f.open = 8080 }, "want deny; the dial of " + prdBGEHost + ":8080 connected"},
		"meter denied":              {svc, prdRoutes, DialTimedOut, DialTimedOut, nil, "want allow; the dial of " + prdBGEHost + ":7997 timed-out"},
		"no ready endpoint":         {svc, prdRoutes, DialTimedOut, DialConnected, idle, "the Service model-serving/bge-bp-bge has no ready endpoint"},
		"a dial Pod not gone":       {svc, prdRoutes, DialTimedOut, DialConnected, stuck, "is not gone: timed out waiting for the condition"},
		"no Service":                {`{"items": []}`, prdRoutes, DialTimedOut, DialConnected, nil, "no region has a Service in namespace model-serving"},
		"no HTTPRoute":              {svc, prdRoutes, DialTimedOut, DialConnected, func(f *prdFake) { f.kinds = "gateways.gateway.networking.k8s.io\n" }, "serves no httproutes.gateway.networking.k8s.io"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &prdFake{dial: &dialFake{t: t, answers: map[string]string{dialControlHost + ":53": DialConnected}},
				services: c.services, kinds: prdKinds, list: prdList, routes: `{"items": [` + c.routes + `]}`, outside: c.outside, meter: c.meter}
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
			// In each region the dial Pods are all deleted first, then each is waited for until it is
			// gone, in the order they were created; a wait that fails ends the waits.
			want := []string{}
			for i := 0; i < len(f.dial.created); i += 2 {
				pair := f.dial.created[i:min(i+2, len(f.dial.created))]
				for _, p := range pair {
					want = append(want, "delete "+p)
				}
				for _, p := range pair {
					want = append(want, "gone "+p)
					if f.goneErr != nil {
						break
					}
				}
			}
			if strings.Join(f.dial.created, " ") != strings.Join(f.dial.deleted, " ") || strings.Join(f.log, ", ") != strings.Join(want, ", ") {
				t.Errorf("Pods created %v, deleted %v; deletes and waits %v, want %v", f.dial.created, f.dial.deleted, f.log, want)
			}
			meters := 0
			for _, p := range f.dial.created {
				if strings.HasPrefix(p, modelNS+"/") && strings.Contains(f.dial.labels[p], ","+modelMeterLabel) {
					meters++
				}
			}
			if c.want == "" && (len(r.run.Steps) != 18 || len(f.dial.created) != 4 || meters != 2) {
				t.Errorf("want per region 9 steps (Services, exposure, routes, Pods, deny and allow at each of 2 TCP ports, delete) and a Pod with the meter's label; got %d steps, Pods %v, labels %v", len(r.run.Steps), f.dial.created, f.dial.labels)
			}
		})
	}
}

func TestPrdG04(t *testing.T) {
	hr := func(name, ns, chart, dims string) string {
		return `{"metadata": {"name": "` + name + `", "namespace": "flux-system"}, "spec": {"targetNamespace": "` + ns + `", "chart": {"spec": {"chart": "` + chart + `"}}, "values": ` + dims + `}}`
	}
	dims := `{"embedding": {"dimensions": 384}}`
	// The release of bp-bge in model-serving, one of bp-bge in another namespace and one of another
	// chart in model-serving, each declaring other dimensions.
	hrs := `{"items": [` + hr("bge-lab", "lab", "bp-bge", `{"embedding": {"dimensions": 768}}`) + `, ` + hr("bp-bge", "model-serving", "bp-bge", dims) + `, ` +
		hr("e5", "model-serving", "bp-e5", `{"embedding": {"dimensions": 1024}}`) + `]}`
	one := func(dims string) string { return `{"items": [` + hr("bp-bge", "model-serving", "bp-bge", dims) + `]}` }
	// The meter's entry of the request; a field left empty is that of an ok, published entry of the
	// token's Organization for embed-default.
	type meterEntry struct {
		org, eventOrg, subject, status, alias, resource string
		unpublished                                     bool
	}
	// The gateway's answer to POST /v1/embeddings; a field left zero is a 200 with one vector of
	// length numbers that echoes the x-request-id.
	type answer struct {
		code, vectors int
		none, noEcho  bool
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
		embed  answer
		entry  meterEntry
		want   string
	}{
		"served":              {"embedding", 384, hrs, answer{}, meterEntry{}, ""},
		"outside":             {"simulation", 384, hrs, answer{}, meterEntry{}, `owned_by "simulation", want embedding`},
		"short vector":        {"embedding", 383, hrs, answer{}, meterEntry{}, "the vector has 383 numbers, the release declares 384"},
		"no vector":           {"embedding", 384, hrs, answer{none: true}, meterEntry{}, "the answer holds 0 vectors, want 1"},
		"two vectors":         {"embedding", 384, hrs, answer{vectors: 2}, meterEntry{}, "the answer holds 2 vectors, want 1"},
		"refused":             {"embedding", 384, hrs, answer{code: http.StatusServiceUnavailable}, meterEntry{}, `POST /v1/embeddings answered 503 "backend-unavailable", want 200`},
		"no request id":       {"embedding", 384, hrs, answer{noEcho: true}, meterEntry{}, `the answer carries x-request-id "", the request prd-g04-`},
		"no dimensions":       {"embedding", 384, one(`{}`), answer{}, meterEntry{}, "declares embedding.dimensions <nil>, not a whole number"},
		"no release":          {"embedding", 384, `{"items": []}`, answer{}, meterEntry{}, "0 HelmReleases of bp-bge target namespace model-serving, want exactly 1"},
		"two releases":        {"embedding", 384, `{"items": [` + hr("a", "model-serving", "bp-bge", dims) + `, ` + hr("b", "model-serving", "bp-bge", dims) + `]}`, answer{}, meterEntry{}, "2 HelmReleases of bp-bge target namespace model-serving, want exactly 1"},
		"failed":              {"embedding", 384, hrs, answer{}, meterEntry{status: "error"}, `the entry has status "error" and published true`},
		"unpublished":         {"embedding", 384, hrs, answer{}, meterEntry{unpublished: true}, `the entry has status "ok" and published false`},
		"another payer":       {"embedding", 384, hrs, answer{}, meterEntry{org: "acme"}, `the entry names Organization "acme", the event "conformance"`},
		"another event payer": {"embedding", 384, hrs, answer{}, meterEntry{eventOrg: "acme"}, `the entry names Organization "conformance", the event "acme"`},
		"another subject":     {"embedding", 384, hrs, answer{}, meterEntry{subject: "acme"}, `the event "conformance", its subject "acme"`},
		"another alias":       {"embedding", 384, hrs, answer{}, meterEntry{alias: "chat-default"}, `the entry names alias "chat-default", the event resource.id "embed-default"`},
		"another resource":    {"embedding", 384, hrs, answer{}, meterEntry{resource: "chat-default"}, `the entry names alias "embed-default", the event resource.id "chat-default"`},
	} {
		t.Run(name, func(t *testing.T) {
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !c.embed.noEcho {
					w.Header().Set("X-Request-Id", req.Header.Get("X-Request-Id"))
				}
				var body struct{ Model, Input string }
				_ = json.NewDecoder(req.Body).Decode(&body)
				if req.Header.Get("Authorization") != "Bearer token" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch req.URL.Path {
				case "/v1/models":
					_, _ = io.WriteString(w, `{"data": [{"id": "embed-default", "owned_by": "`+c.owner+`"}]}`)
				case "/v1/embeddings":
					if body.Model != prdEmbedAlias || body.Input == "" {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"error": {"code": "model-not-found"}}`)
						return
					}
					if c.embed.code != 0 {
						w.WriteHeader(c.embed.code)
						_, _ = io.WriteString(w, `{"error": {"code": "backend-unavailable"}}`)
						return
					}
					v, data := strings.TrimSuffix(strings.Repeat("0.5,", c.length), ","), []string{}
					for i := 0; i < max(c.embed.vectors, 1) && !c.embed.none; i++ {
						data = append(data, fmt.Sprintf(`{"index": %d, "embedding": [%s]}`, i, v))
					}
					_, _ = io.WriteString(w, `{"data": [`+strings.Join(data, ", ")+`]}`)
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
