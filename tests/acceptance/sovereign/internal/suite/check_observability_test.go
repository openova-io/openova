package suite

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The tests of check FND-G19. obsFake is a Sovereign of two regions: kubectl
// answers from each region's nodes, collector DaemonSet and collector
// workloads, and plays the dial Pod, whose writes reach the region's OTLP
// collector, which files what it is sent into the region's three stores; the
// forwards are, per region, the metric store with the
// Alertmanager behind it, the log store, the trace store, and a NATS server.
// The Alertmanager plays the alert relay: each alert it is posted is
// published on the bus as an event of ADR-0035 O7, firing while its end is in
// the future and resolved once it is not. Each region's knobs break one link.

// obsRegionFake is one region and its faults.
type obsRegionFake struct {
	id         string
	nodes      []string
	ds         map[string]int // DaemonSet fields (generation, observedGeneration, desired, ready, updated, available); nil: not found
	collectors []string       // the workloads labelled as a collector, "<Kind> <ns>/<name>"
	series     map[string]string

	podNotReady  bool   // the dial Pod
	podStays     bool   // its deletion fails
	dialOut      string // nc's words of a dial to the collector that fails; "": it connects
	writeOut     string // the whole output of a write; "": the collector's answer
	otlpStatus   int    // the collector's answer; 0: 200
	otlpAnswer   string // its body
	dropMetric   bool
	metricValue  string // the value the metric store files; "": the value written
	dropLog      bool
	logSuffix    string // appended to the line the log store files
	dropTrace    bool
	spanName     string // the name the trace store files; "": the name written
	storeStatus  map[string]int
	amStatus     int
	busAuth      bool
	noFiring     bool
	twoFiring    bool
	noResolved   bool
	thirdEvent   bool
	resolvedID   string // the alertId of the resolved event; "": the fingerprint
	firingMutate func(env map[string]any)

	mu        sync.Mutex
	samples   map[string]string   // query -> value
	logs      map[string][]string // query -> lines
	traces    map[string][]string // trace id -> span names
	posts     []obsPosted
	calls     map[string]int // path -> requests
	bus       *obsBusFake
	nextEvent int
}

// obsPosted is one alert the Alertmanager was posted.
type obsPosted struct {
	labels   map[string]string
	startsAt string
	endsAt   time.Time
}

func newObsRegion(id string) *obsRegionFake {
	return &obsRegionFake{id: id, nodes: []string{id + "-n1", id + "-n2", id + "-n3"},
		ds:         map[string]int{"generation": 3, "observedGeneration": 3, "desired": 3, "ready": 3, "updated": 3, "available": 3},
		collectors: []string{"DaemonSet opentelemetry/opentelemetry-opentelemetry-collector-agent"},
		series:     map[string]string{id + "-n1": "41", id + "-n2": "38", id + "-n3": "40"},
		samples:    map[string]string{}, logs: map[string][]string{}, traces: map[string][]string{}, calls: map[string]int{}}
}

type obsFake struct {
	t         *testing.T
	regions   map[string]*obsRegionFake
	mu        sync.Mutex
	forwarded []string
	stopped   int
	created   []string // the dial Pods, "<region> <ns>/<name>"
	deleted   []string
}

func newObsFake(t *testing.T) *obsFake {
	return &obsFake{t: t, regions: map[string]*obsRegionFake{"region-a": newObsRegion("region-a"), "region-b": newObsRegion("region-b")}}
}

const obsCollectorHost = "opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local"

// dialPod answers the calls that start, use and delete a dial Pod; false: args
// is no such call.
func (f *obsFake) dialPod(g *obsRegionFake, stdin io.Reader, args []string) ([]byte, error, bool) {
	if len(args) < 4 || args[0] != "-n" {
		return nil, nil, false
	}
	ns := args[1]
	switch line := strings.Join(args[2:], " "); {
	case line == "create -f -":
		var pod struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.NewDecoder(stdin).Decode(&pod); err != nil || pod.Kind != "Pod" || ns != "catalyst-system" {
			return nil, fmt.Errorf("create %+v in %s: %v; want a dial Pod in catalyst-system", pod, ns, err), true
		}
		f.created = append(f.created, g.id+" "+ns+"/"+pod.Metadata.Name)
		return nil, nil, true
	case strings.HasPrefix(line, "wait --for=condition=Ready pod/"):
		if g.podNotReady {
			return nil, errors.New("timed out waiting for the condition"), true
		}
		return nil, nil, true
	case strings.HasPrefix(line, "delete pod "):
		if g.podStays {
			return nil, errors.New("the deletion was refused"), true
		}
		f.deleted = append(f.deleted, g.id+" "+ns+"/"+args[4])
		return nil, nil, true
	case args[2] == "exec" && len(args) > 11:
		script, _ := io.ReadAll(stdin)
		in := args[slices.Index(args, "--")+1:] // sh -s -- <the script's arguments>
		switch string(script) {
		case dialScript:
			if len(in) != 7 || in[5] != obsCollectorHost || in[6] != "4318" {
				return nil, fmt.Errorf("unexpected dial %v", in), true
			}
			if g.dialOut != "" {
				return []byte("control_rc=0\ncontrol_out=open\ntarget_rc=1\ntarget_out=" + g.dialOut + "\n"), nil, true
			}
			return []byte("control_rc=0\ncontrol_out=open\ntarget_rc=0\ntarget_out=open\n"), nil, true
		case obsWriteScript:
			if g.writeOut != "" {
				return []byte(g.writeOut), nil, true
			}
			path, ok := strings.CutPrefix(in[3], "http://"+obsCollectorHost+":4318")
			if !ok {
				return nil, fmt.Errorf("unexpected write to %s", in[3]), true
			}
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(in[5]))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			g.collector(w, req)
			if w.Code != http.StatusOK { // wget drops the body of a refusal
				return fmt.Appendf(nil, "\nwrite_rc=1\nwrite_said=  HTTP/1.1 %d X wget: server returned error: HTTP/1.1 %d X\n", w.Code, w.Code), nil, true
			}
			return fmt.Appendf(nil, "%s\nwrite_rc=0\nwrite_said=  HTTP/1.1 200 OK   Content-Type: application/json\n", w.Body.String()), nil, true
		}
	}
	return nil, nil, false
}

func (f *obsFake) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	g := f.regions[r.ID]
	if out, err, ok := f.dialPod(g, stdin, args); ok {
		return out, err
	}
	list := func(items []map[string]any) ([]byte, error) { return json.Marshal(map[string]any{"items": items}) }
	switch strings.Join(args, " ") {
	case "get nodes -o json":
		items := []map[string]any{}
		for _, n := range g.nodes {
			items = append(items, map[string]any{"kind": "Node", "metadata": map[string]any{"name": n}})
		}
		return list(items)
	case "-n opentelemetry get daemonset opentelemetry-opentelemetry-collector-agent -o json":
		if g.ds == nil {
			return nil, fmt.Errorf("[%s] kubectl get daemonset: NotFound", r.ID)
		}
		return json.Marshal(map[string]any{"kind": "DaemonSet", "metadata": map[string]any{"generation": g.ds["generation"]},
			"status": map[string]any{"observedGeneration": g.ds["observedGeneration"], "desiredNumberScheduled": g.ds["desired"],
				"numberReady": g.ds["ready"], "updatedNumberScheduled": g.ds["updated"], "numberAvailable": g.ds["available"]}})
	case "get daemonsets,deployments,statefulsets -A -l app.kubernetes.io/name in (opentelemetry-collector,alloy) -o json":
		items := []map[string]any{}
		for _, c := range g.collectors {
			kind, ref, _ := strings.Cut(c, " ")
			ns, name, _ := strings.Cut(ref, "/")
			items = append(items, map[string]any{"kind": kind, "metadata": map[string]any{"namespace": ns, "name": name}})
		}
		return list(items)
	}
	return nil, fmt.Errorf("[%s] unexpected kubectl %s", r.ID, strings.Join(args, " "))
}

func (f *obsFake) forward(_ context.Context, r kube.Region, ns, service string, port int) (string, func(), error) {
	g := f.regions[r.ID]
	key := fmt.Sprintf("%s/%s:%d", ns, service, port)
	f.mu.Lock()
	f.forwarded = append(f.forwarded, r.ID+" "+key)
	f.mu.Unlock()
	stop := func() {
		f.mu.Lock()
		f.stopped++
		f.mu.Unlock()
	}
	if key == "nats-system/nats-jetstream:4222" {
		b := newObsBus(f.t, g.busAuth)
		g.mu.Lock()
		g.bus = b
		g.mu.Unlock()
		return b.addr, func() { b.close(); stop() }, nil
	}
	var h http.HandlerFunc
	switch key {
	case "opentelemetry/opentelemetry-opentelemetry-collector:4318":
		// The receivers listen on the pod's address, a forward dials its loopback.
		h = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	case "mimir/mimir-gateway:80":
		h = g.mimir
	case "loki/loki:3100":
		h = g.loki
	case "tempo/tempo:3200":
		h = g.tempo
	default:
		return "", nil, fmt.Errorf("no Service %s", key)
	}
	srv := httptest.NewServer(h)
	return strings.TrimPrefix(srv.URL, "http://"), func() { srv.Close(); stop() }, nil
}

// obsAttrsOf reads OTLP/JSON attributes into a map.
func obsAttrsOf(v any) map[string]string {
	out := map[string]string{}
	l, _ := v.([]any)
	for _, a := range l {
		m, _ := a.(map[string]any)
		val, _ := m["value"].(map[string]any)
		s, _ := val["stringValue"].(string)
		k, _ := m["key"].(string)
		out[k] = s
	}
	return out
}

// obsDig walks the keys of path; on the way it steps into the first element
// of a list. The value at the end is returned as it is.
func obsDig(v any, path ...string) any {
	for _, p := range path {
		if l, ok := v.([]any); ok {
			if len(l) == 0 {
				return nil
			}
			v = l[0]
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func (g *obsRegionFake) count(path string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls[path]++
	return g.storeStatus[path]
}

// collector files what it is sent into the region's stores.
func (g *obsRegionFake) collector(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&body) != nil {
		http.Error(w, "want OTLP/JSON", http.StatusBadRequest)
		return
	}
	if g.otlpStatus != 0 {
		http.Error(w, "refused", g.otlpStatus)
		return
	}
	g.mu.Lock()
	switch r.URL.Path {
	case "/v1/metrics":
		res := obsDig(body, "resourceMetrics")
		m := obsDig(res, "scopeMetrics", "metrics")
		dp := obsDig(m, "gauge", "dataPoints")
		attrs := obsAttrsOf(obsDig(dp, "attributes"))
		q := fmt.Sprintf(`%s{acceptance_run=%q,acceptance_region=%q}`, obsDig(m, "name"), attrs["acceptance_run"], attrs["acceptance_region"])
		v, _ := obsDig(dp, "asInt").(string)
		if g.metricValue != "" {
			v = g.metricValue
		}
		if !g.dropMetric && obsAttrsOf(obsDig(res, "resource", "attributes"))["service.name"] == "acceptance-fnd-g19" {
			g.samples[q] = v
		}
	case "/v1/logs":
		res := obsDig(body, "resourceLogs")
		rec := obsDig(res, "scopeLogs", "logRecords")
		line, _ := obsDig(rec, "body", "stringValue").(string)
		run := obsAttrsOf(obsDig(rec, "attributes"))["acceptance_run"]
		q := fmt.Sprintf(`{service_name=%q} |= %q`, obsAttrsOf(obsDig(res, "resource", "attributes"))["service.name"], run)
		if !g.dropLog {
			g.logs[q] = append(g.logs[q], line+g.logSuffix)
		}
	case "/v1/traces":
		spans := obsDig(body, "resourceSpans", "scopeSpans", "spans")
		name, _ := obsDig(spans, "name").(string)
		id, _ := obsDig(spans, "traceId").(string)
		if g.spanName != "" {
			name = g.spanName
		}
		if !g.dropTrace {
			g.traces[id] = []string{"other span", name}
		}
	}
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, obsOr(g.otlpAnswer, "{}"))
}

func obsOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func obsWriteJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// mimir answers instant queries and plays the Alertmanager and the relay.
func (g *obsRegionFake) mimir(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Scope-OrgID") != "anonymous" {
		http.Error(w, "no org id", http.StatusUnauthorized)
		return
	}
	if status := g.count(r.URL.Path); status != 0 {
		http.Error(w, "store fault", status)
		return
	}
	switch r.URL.Path {
	case "/prometheus/api/v1/query":
		q := r.URL.Query().Get("query")
		result := []any{}
		g.mu.Lock()
		if q == "count by (node) (container_memory_working_set_bytes)" {
			for n, v := range g.series {
				result = append(result, map[string]any{"metric": map[string]string{"node": n}, "value": []any{1764585600.5, v}})
			}
		} else if v, ok := g.samples[q]; ok {
			result = append(result, map[string]any{"metric": map[string]string{"__name__": "acceptance_fnd_g19_probe"}, "value": []any{1764585600.5, v}})
		}
		g.mu.Unlock()
		obsWriteJSON(w, map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	case "/alertmanager/api/v2/alerts":
		g.alerts(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (g *obsRegionFake) loki(w http.ResponseWriter, r *http.Request) {
	if status := g.count(r.URL.Path); status != 0 {
		http.Error(w, "store fault", status)
		return
	}
	if r.URL.Path != "/loki/api/v1/query_range" {
		http.NotFound(w, r)
		return
	}
	g.mu.Lock()
	values := [][]string{}
	for i, l := range g.logs[r.URL.Query().Get("query")] {
		values = append(values, []string{strconv.Itoa(1764585600000000000 + i), l})
	}
	g.mu.Unlock()
	result := []any{}
	if len(values) > 0 {
		result = append(result, map[string]any{"stream": map[string]string{"service_name": "acceptance-fnd-g19"}, "values": values})
	}
	obsWriteJSON(w, map[string]any{"status": "success", "data": map[string]any{"resultType": "streams", "result": result}})
}

func (g *obsRegionFake) tempo(w http.ResponseWriter, r *http.Request) {
	if status := g.count("/api/traces/"); status != 0 {
		http.Error(w, "store fault", status)
		return
	}
	id, ok := strings.CutPrefix(r.URL.Path, "/api/traces/")
	g.mu.Lock()
	names, found := g.traces[id]
	g.mu.Unlock()
	if !ok || !found {
		http.Error(w, "trace not found", http.StatusNotFound)
		return
	}
	spans := []any{}
	for _, n := range names {
		spans = append(spans, map[string]any{"name": n, "spanId": "AAAAAAAAAAA="})
	}
	obsWriteJSON(w, map[string]any{"batches": []any{map[string]any{"scopeSpans": []any{map[string]any{"spans": spans}}}}})
}

// alerts takes the posted alerts and publishes their events as the relay does.
func (g *obsRegionFake) alerts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if g.amStatus != 0 {
		http.Error(w, "refused", g.amStatus)
		return
	}
	var alerts []struct {
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
		StartsAt    string            `json:"startsAt"`
		EndsAt      string            `json:"endsAt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&alerts); err != nil || len(alerts) == 0 {
		http.Error(w, "want a list of alerts", http.StatusBadRequest)
		return
	}
	for _, a := range alerts {
		ends, err := time.Parse(time.RFC3339Nano, a.EndsAt)
		if err != nil {
			http.Error(w, "endsAt", http.StatusBadRequest)
			return
		}
		g.mu.Lock()
		g.posts = append(g.posts, obsPosted{labels: a.Labels, startsAt: a.StartsAt, endsAt: ends})
		bus := g.bus
		g.mu.Unlock()
		state := "firing"
		if !ends.After(time.Now()) {
			state = "resolved"
		}
		// Another alert of the region, and a message that is no event, come first.
		g.publish(map[string]string{"alertname": "KubeNodeNotReady", "severity": "warning"}, nil, "firing", "2026-12-01T09:00:00Z", "other-fp")
		bus.raw([]byte("not an event"))
		start := a.StartsAt
		switch {
		case state == "firing" && g.noFiring, state == "resolved" && g.noResolved:
		case state == "firing":
			g.publish(a.Labels, a.Annotations, state, start, "fp-"+g.id)
			if g.twoFiring {
				g.publish(a.Labels, a.Annotations, state, start, "fp-"+g.id)
			}
		default:
			g.publish(a.Labels, a.Annotations, state, start, obsOr(g.resolvedID, "fp-"+g.id))
			if g.thirdEvent {
				g.publish(a.Labels, a.Annotations, "firing", start, "fp-"+g.id)
			}
		}
	}
	w.WriteHeader(http.StatusOK)
}

// publish puts one event of ADR-0035 O7 on the bus, built with the fixture of FND-204.
func (g *obsRegionFake) publish(labels, annotations map[string]string, state, startsAt, fingerprint string) {
	cluster := "canonical-" + g.id
	d := AlertData{AlertID: fingerprint, Organization: labels["organization"], Cluster: cluster, Namespace: labels["namespace"],
		Name: labels["alertname"], State: state, Severity: labels["severity"], StartsAt: startsAt,
		Summary: annotations["summary"], Labels: labels}
	g.mu.Lock()
	g.nextEvent++
	id := fmt.Sprintf("event-%s-%d", g.id, g.nextEvent)
	bus := g.bus
	g.mu.Unlock()
	msg, err := SyntheticAlertEvent(d, id, "alert-relay/t1.omani.works/"+cluster, time.Now())
	if err != nil {
		panic(err)
	}
	if state == "firing" && g.firingMutate != nil && labels["acceptance_run"] != "" {
		var env map[string]any
		_ = json.Unmarshal(msg, &env)
		g.firingMutate(env)
		msg, _ = json.Marshal(env)
	}
	bus.hmsg(msg)
}

// obsBusFake is a NATS server that delivers what is published to its subscribers.
type obsBusFake struct {
	ln   net.Listener
	addr string
	auth bool
	mu   sync.Mutex
	subs []net.Conn
	wg   sync.WaitGroup
}

func newObsBus(t *testing.T, auth bool) *obsBusFake {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &obsBusFake{ln: ln, addr: ln.Addr().String(), auth: auth}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b.wg.Add(1)
			go b.serve(c)
		}
	}()
	return b
}

func (b *obsBusFake) serve(c net.Conn) {
	defer b.wg.Done()
	_, _ = fmt.Fprintf(c, "INFO {\"server_id\":\"fake\",\"headers\":true,\"auth_required\":%t}\r\n", b.auth)
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		f := strings.Fields(line)
		switch {
		case len(f) == 0:
		case f[0] == "SUB" && len(f) == 3 && f[1] == AlertSubject:
			b.mu.Lock()
			b.subs = append(b.subs, c)
			b.mu.Unlock()
		case f[0] == "PING":
			b.mu.Lock()
			_, _ = io.WriteString(c, "PONG\r\n")
			b.mu.Unlock()
		}
	}
}

func (b *obsBusFake) send(frame string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.subs {
		_, _ = io.WriteString(c, frame)
	}
}

// hmsg publishes a message with a header block, as JetStream publishes do.
func (b *obsBusFake) hmsg(payload []byte) {
	hdr := "NATS/1.0\r\nNats-Msg-Id: x\r\n\r\n"
	b.send(fmt.Sprintf("HMSG %s 1 %d %d\r\n%s%s\r\n", AlertSubject, len(hdr), len(hdr)+len(payload), hdr, payload))
}

// raw publishes a message without headers.
func (b *obsBusFake) raw(payload []byte) {
	b.send(fmt.Sprintf("MSG %s 1 %d\r\n%s\r\n", AlertSubject, len(payload), payload))
}

func (b *obsBusFake) close() {
	_ = b.ln.Close()
	b.mu.Lock()
	for _, c := range b.subs {
		_ = c.Close()
	}
	b.mu.Unlock()
}

// obsTestWaits are short waits; a wait that ends fails a step within it.
var obsTestWaits = obsWaits{telemetry: time.Second, fire: 1500 * time.Millisecond, resolve: 1500 * time.Millisecond,
	settle: 200 * time.Millisecond, every: 20 * time.Millisecond, call: 2 * time.Second}

func runObservability(t *testing.T, configure func(f *obsFake)) (*obsFake, []*Step) {
	t.Helper()
	f := newObsFake(t)
	if configure != nil {
		configure(f)
	}
	c := observabilityCheck{kubectl: f.kubectl, forward: f.forward, waits: obsTestWaits, now: time.Now}
	r := runCheck(t, "none", c, &CheckContext{})
	steps := []*Step{}
	for _, s := range r.run.Steps {
		if s.Journey == observabilityID {
			steps = append(steps, s)
		}
	}
	return f, steps
}

// obsStep returns the step FND-G19.<n>.
func obsStep(t *testing.T, steps []*Step, n int) *Step {
	t.Helper()
	id := fmt.Sprintf("%s.%d", observabilityID, n)
	for _, s := range steps {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no step %s in %d steps", id, len(steps))
	return nil
}

func TestObservabilityRegistered(t *testing.T) {
	c, ok := registry[observabilityID]
	if !ok || observabilityID != "FND-G19" {
		t.Fatalf("check %s is not registered", observabilityID)
	}
	if w := c.(observabilityCheck).waits; w.telemetry != 5*time.Minute || w.resolve <= 5*time.Minute {
		t.Errorf("waits %+v: want five minutes for the telemetry (the clause) and more than the Alertmanager's group_interval of 5 minutes for the resolution", w)
	}
}

// TestObservabilityPassesInEveryRegion: in both regions the four steps pass,
// each region's alert is posted with its own labels and resolved, and every
// forward is stopped.
func TestObservabilityPassesInEveryRegion(t *testing.T) {
	f, steps := runObservability(t, nil)
	if len(steps) != 8 {
		t.Fatalf("%d steps, want 4 per region: %+v", len(steps), steps)
	}
	for i, s := range steps {
		if s.Status != Pass {
			t.Errorf("step %s (%s): %s %s, want PASS", s.ID, s.Name, s.Status, s.Error)
		}
		if region := []string{"region-a", "region-b"}[i/4]; !strings.HasPrefix(s.Name, region+": ") {
			t.Errorf("step %s is named %q, want it to start with %s", s.ID, s.Name, region)
		}
	}
	if got := obsSortedKeys(obsStep(t, steps, 2).Evidence["found_after_seconds"].(map[string]float64)); !slices.Equal(got, []string{"log line", "metric", "trace"}) {
		t.Errorf("found %v, want the log line, the metric and the trace", got)
	}
	for n, region := range map[int]string{4: "region-a", 8: "region-b"} {
		ev := obsStep(t, steps, n).Evidence
		if ev["alert_id"] != "fp-"+region || ev["cluster"] != "canonical-"+region || len(ev["events"].([]string)) != 2 {
			t.Errorf("step %d evidence %v, want alertId fp-%s, cluster canonical-%s and two events", n, ev, region, region)
		}
		g := f.regions[region]
		if len(g.posts) != 2 || g.posts[0].labels["acceptance_region"] != region || g.posts[0].labels["synthetic"] != "true" {
			t.Fatalf("%s: posts %+v, want the alert of the region and its resolution", region, g.posts)
		}
		start, err := time.Parse(time.RFC3339Nano, g.posts[0].startsAt)
		if err != nil || !g.posts[0].endsAt.Equal(start.Add(15*time.Minute)) || g.posts[1].endsAt.After(time.Now()) {
			t.Errorf("%s: the alert was posted to end at %v and resolved at %v, want 15 minutes after its start %s and then now", region, g.posts[0].endsAt, g.posts[1].endsAt, g.posts[0].startsAt)
		}
	}
	if len(f.forwarded) != 8 || f.stopped != 8 {
		t.Errorf("forwards %v, %d stopped; want four per region, all stopped", f.forwarded, f.stopped)
	}
	if len(f.created) != 2 || !slices.Equal(f.created, f.deleted) {
		t.Errorf("dial Pods created %v, deleted %v; want one per region, deleted", f.created, f.deleted)
	}
}

// TestObservabilityCollectorFails: step 1 fails on each defect of the collector.
func TestObservabilityCollectorFails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		break_     func(g *obsRegionFake)
	}{
		{"a pod is not Ready", "has 2 Ready, 3 updated and 3 available pods of 3", func(g *obsRegionFake) { g.ds["ready"] = 2 }},
		{"a node has no pod", "schedules 2 pods on 3 nodes", func(g *obsRegionFake) {
			g.ds["desired"], g.ds["ready"], g.ds["updated"], g.ds["available"] = 2, 2, 2, 2
		}},
		{"a new spec is not observed", "observed at generation 2, its spec is at 3", func(g *obsRegionFake) { g.ds["observedGeneration"] = 2 }},
		{"a second collector runs", "want only DaemonSet opentelemetry/opentelemetry-opentelemetry-collector-agent", func(g *obsRegionFake) {
			g.collectors = append(g.collectors, "Deployment alloy/alloy")
		}},
		{"the collector is missing", "read the DaemonSet opentelemetry/opentelemetry-opentelemetry-collector-agent", func(g *obsRegionFake) {
			g.ds, g.collectors = nil, nil
		}},
		{"the region lists no node", "the region lists no node", func(g *obsRegionFake) { g.nodes = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, steps := runObservability(t, func(f *obsFake) { tc.break_(f.regions["region-b"]) })
			if s := obsStep(t, steps, 5); s.Status != Fail || !strings.Contains(s.Error, tc.want) {
				t.Errorf("step 5: %s %q, want FAIL with %q", s.Status, s.Error, tc.want)
			}
			if s := obsStep(t, steps, 1); s.Status != Pass {
				t.Errorf("step 1 of the sound region: %s %s, want PASS", s.Status, s.Error)
			}
		})
	}
}

// TestObservabilityTelemetryFails: step 2 fails on each signal that is not
// found, or found with another value, within the wait, and at once on a store
// or a collector that refuses.
func TestObservabilityTelemetryFails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		break_     func(g *obsRegionFake)
		calls      string // a path read exactly once: no second request after the refusal
	}{
		{"the metric never arrives", "timed out after 1s", func(g *obsRegionFake) { g.dropMetric = true }, ""},
		{"the metric has another value", `returns the value "7", want`, func(g *obsRegionFake) { g.metricValue = "7" }, ""},
		{"the log line never arrives", "not found yet: log line", func(g *obsRegionFake) { g.dropLog = true }, ""},
		{"the log line is changed", "returns 1 other lines", func(g *obsRegionFake) { g.logSuffix = " (truncated)" }, ""},
		{"the trace never arrives", "does not hold trace", func(g *obsRegionFake) { g.dropTrace = true }, ""},
		{"the trace lacks the span", `holds the spans ["other span" "renamed"]`, func(g *obsRegionFake) { g.spanName = "renamed" }, ""},
		{"the log store refuses", "the log store answered the query", func(g *obsRegionFake) {
			g.storeStatus = map[string]int{"/loki/api/v1/query_range": 500}
		}, "/loki/api/v1/query_range"},
		{"the metric store refuses", "the metric store answered the query", func(g *obsRegionFake) {
			g.storeStatus = map[string]int{"/prometheus/api/v1/query": 503}
		}, ""}, // step 3 reads the same path once more
		{"the trace store refuses", "want 200 or 404", func(g *obsRegionFake) { g.storeStatus = map[string]int{"/api/traces/": 500} }, "/api/traces/"},
		{"the collector refuses", "the collector answered POST /v1/metrics with 400", func(g *obsRegionFake) { g.otlpStatus = 400 }, ""},
		{"the dial Pod is not Ready", "is not Ready", func(g *obsRegionFake) { g.podNotReady = true }, ""},
		{"the dial Pod stays", "the deletion was refused", func(g *obsRegionFake) { g.podStays = true }, ""},
		{"the collector is closed to its callers", "port 4318: timed-out", func(g *obsRegionFake) { g.dialOut = "nc: connect: Connection timed out" }, ""},
		{"the collector hangs up", "POST /v1/metrics: no answer (wget ended with 1)", func(g *obsRegionFake) {
			g.writeOut = "\nwrite_rc=1\nwrite_said=wget: error getting response\n"
		}, ""},
		{"the answer breaks off", "the answer 200 broke off", func(g *obsRegionFake) {
			g.writeOut = "{\nwrite_rc=1\nwrite_said=  HTTP/1.1 200 OK wget: connection closed prematurely\n"
		}, ""},
		{"the write prints nothing", "printed no result", func(g *obsRegionFake) { g.writeOut = "\n" }, ""},
		{"the collector rejects a point", "rejected 1 items", func(g *obsRegionFake) {
			g.otlpAnswer = `{"partialSuccess":{"rejectedDataPoints":"1","errorMessage":"out of order"}}`
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, steps := runObservability(t, func(f *obsFake) { tc.break_(f.regions["region-a"]) })
			if s := obsStep(t, steps, 2); s.Status != Fail || !strings.Contains(s.Error, tc.want) {
				t.Errorf("step 2: %s %q, want FAIL with %q", s.Status, s.Error, tc.want)
			}
			if s := obsStep(t, steps, 6); s.Status != Pass {
				t.Errorf("step 6 of the sound region: %s %s, want PASS", s.Status, s.Error)
			}
			if !f.regions["region-a"].podStays && !slices.Equal(f.created, f.deleted) {
				t.Errorf("dial Pods created %v, deleted %v; want every one deleted", f.created, f.deleted)
			}
			if tc.calls != "" {
				if n := f.regions["region-a"].calls[tc.calls]; n != 1 {
					t.Errorf("%s was read %d times, want once: a refusal is not read again", tc.calls, n)
				}
			}
		})
	}
}

// TestObservabilityContainerMetricFails: step 3 fails when a node of the
// region has no series of container_memory_working_set_bytes.
func TestObservabilityContainerMetricFails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		series     func(g *obsRegionFake) map[string]string
	}{
		{"one node is missing", "no series for the nodes [region-a-n2]", func(g *obsRegionFake) map[string]string {
			return map[string]string{"region-a-n1": "41", "region-a-n3": "40", "a-deleted-node": "12"}
		}},
		{"a node counts zero", "no series for the nodes [region-a-n1]", func(g *obsRegionFake) map[string]string {
			return map[string]string{"region-a-n1": "0", "region-a-n2": "38", "region-a-n3": "40"}
		}},
		{"the store holds none", "no series for the nodes [region-a-n1 region-a-n2 region-a-n3]", func(g *obsRegionFake) map[string]string { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, steps := runObservability(t, func(f *obsFake) { g := f.regions["region-a"]; g.series = tc.series(g) })
			if s := obsStep(t, steps, 3); s.Status != Fail || !strings.Contains(s.Error, tc.want) {
				t.Errorf("step 3: %s %q, want FAIL with %q", s.Status, s.Error, tc.want)
			}
		})
	}
}

// TestObservabilityAlertFails: step 4 fails on each defect of the round trip,
// and the alert is resolved also then.
func TestObservabilityAlertFails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		break_     func(g *obsRegionFake)
	}{
		{"the event lacks a field", "fails the field check: data has no field summary", func(g *obsRegionFake) {
			g.firingMutate = func(env map[string]any) { delete(env["data"].(map[string]any), "summary") }
		}},
		{"the event has another summary", "has summary", func(g *obsRegionFake) {
			g.firingMutate = func(env map[string]any) { env["data"].(map[string]any)["summary"] = "something else" }
		}},
		{"the event lost a label", "has the labels", func(g *obsRegionFake) {
			g.firingMutate = func(env map[string]any) { delete(env["data"].(map[string]any)["labels"].(map[string]any), "synthetic") }
		}},
		{"the event names an Organization", "names the Organization", func(g *obsRegionFake) {
			g.firingMutate = func(env map[string]any) {
				env["data"].(map[string]any)["organization"], env["subject"] = "acme", "acme"
			}
		}},
		{"the event has another start", "has startsAt", func(g *obsRegionFake) {
			g.firingMutate = func(env map[string]any) { env["data"].(map[string]any)["startsAt"] = "2026-01-01T00:00:00Z" }
		}},
		{"the event has another source", "has source", func(g *obsRegionFake) {
			g.firingMutate = func(env map[string]any) { env["source"] = "alertmanager/t1.omani.works" }
		}},
		{"no firing event", "the firing event did not arrive", func(g *obsRegionFake) { g.noFiring = true }},
		{"two firing events", "a second firing event", func(g *obsRegionFake) { g.twoFiring = true }},
		{"no resolved event", "the resolved event did not arrive", func(g *obsRegionFake) { g.noResolved = true }},
		{"the resolution is another alert", `has alertId "fp-other"`, func(g *obsRegionFake) { g.resolvedID = "fp-other" }},
		{"a third event follows", "a third event", func(g *obsRegionFake) { g.thirdEvent = true }},
		{"the bus asks for a credential", "asks for a credential", func(g *obsRegionFake) { g.busAuth = true }},
		{"the Alertmanager refuses", "answered POST /alertmanager/api/v2/alerts with 400", func(g *obsRegionFake) { g.amStatus = 400 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, steps := runObservability(t, func(f *obsFake) { tc.break_(f.regions["region-a"]) })
			if s := obsStep(t, steps, 4); s.Status != Fail || !strings.Contains(s.Error, tc.want) {
				t.Errorf("step 4: %s %q, want FAIL with %q", s.Status, s.Error, tc.want)
			}
			if s := obsStep(t, steps, 8); s.Status != Pass {
				t.Errorf("step 8 of the sound region: %s %s, want PASS", s.Status, s.Error)
			}
			g := f.regions["region-a"]
			if g.amStatus != 0 || g.busAuth {
				return // nothing was raised
			}
			if len(g.posts) < 2 || g.posts[len(g.posts)-1].endsAt.After(time.Now()) {
				t.Errorf("posts %+v: the alert was not resolved after the failure", g.posts)
			}
		})
	}
}

// TestObservabilityBusReader: the reader delivers the payload of a message
// with and without a header block and refuses a frame that is no message.
func TestObservabilityBusReader(t *testing.T) {
	b := newObsBus(t, false)
	defer b.close()
	sub, err := natsSubscribe(context.Background(), b.addr, AlertSubject, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.close()
	b.raw([]byte(`{"one":1}`))
	b.hmsg([]byte(`{"two":2}`))
	b.send("MSG " + AlertSubject + " 1 x\r\n")
	got := []string{}
	for len(got) < 2 { // both are delivered before the reader reaches the bad frame
		select {
		case m := <-sub.msgs:
			got = append(got, string(m))
		case <-time.After(2 * time.Second):
			t.Fatalf("messages %v, want two", got)
		}
	}
	if !slices.Equal(got, []string{`{"one":1}`, `{"two":2}`}) {
		t.Errorf("payloads %q, want the two bodies without the header block", got)
	}
	select {
	case err := <-sub.errc:
		if !strings.Contains(err.Error(), "not a message") {
			t.Errorf("error %v, want one that names the bus frame as not a message", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("a bus frame with a length that is not a number was accepted")
	}
}

// obsSortedKeys lists the keys of m in order.
func obsSortedKeys(m map[string]float64) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
