package suite

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check FND-G19, Observability (FND-205; ADR-0035). In every region of the
// run, one region after the other, four steps:
//
//  1. One collector is Ready. The DaemonSet opentelemetry-opentelemetry-collector-agent
//     of the namespace opentelemetry (O1, O2) is observed at its generation and
//     schedules, runs Ready, updated and available one pod on every node of the
//     region (kubectl get nodes); and it is the only workload of the region
//     labelled as a telemetry collector (app.kubernetes.io/name
//     opentelemetry-collector or alloy, any namespace).
//  2. A metric, a log line and a trace written by the check are found in the
//     stores of the region within five minutes (O3). The check writes, over
//     OTLP/HTTP to the collector's Service on port 4318 (O5), one gauge sample
//     acceptance_fnd_g19_probe with the labels acceptance_run and
//     acceptance_region and a value of its own, one log line that names the run
//     and the region, and one span of a new trace; the collector must answer
//     each with 200 and reject nothing. It then reads the metric store (Mimir,
//     tenant anonymous) until the sample has that value, the log store (Loki)
//     until the line is there word for word under service_name
//     acceptance-fnd-g19, and the trace store (Tempo) until the trace holds
//     the span. A store that answers with an error status fails the step at
//     once; only an empty answer (Tempo: 404) is read again.
//  3. container_memory_working_set_bytes is in the metric store of the region
//     for every node of the region (the kubelet scrape of O3, labelled with the
//     node).
//  4. A synthetic alert makes the round trip (O6 to O8). The check subscribes
//     to the subject catalyst.alert.changed.v1 on the region's bus, posts an
//     alert AcceptanceSyntheticAlert with the labels acceptance_run,
//     acceptance_region, severity info and synthetic true to the region's
//     Alertmanager (tenant anonymous), and waits for its event: exactly one
//     firing event that passes the field check of FND-204 (CheckAlertEvent),
//     with the posted name, labels, summary and startsAt, no Organization, and
//     the source alert-relay/<fqdn>/<cluster>. It then resolves the alert and
//     waits for exactly one resolved event with the same alertId; no third
//     event of the alert may follow within the settle time.
//
// The reads go through kubectl get, and the calls of the stores and of the bus
// through kubectl port-forward to the Services, so they answer the check
// whatever their network policies admit. The writes to the collector do not: a
// port-forward connects to the loopback address of the pod, and the receivers
// listen on the pod's own address alone, so it only ever ends in an EOF. The
// check writes as a caller does, through the Service, from a dial Pod in the
// namespace that the collector's policy admits; the Pod is the one object the
// check creates, and it deletes it before the step ends. What the check
// writes stays in the stores until their retention drops it; the alert is
// posted with an end 15 minutes after its start, so the Alertmanager resolves
// it by itself, and the check resolves it at once also when a step after the
// post fails.
const observabilityID = "FND-G19"

const (
	obsCollectorNS = "opentelemetry"
	// obsWriterNS is the namespace that the collector's policy admits on its
	// OTLP ports.
	obsWriterNS    = "catalyst-system"
	obsCollector   = "opentelemetry-opentelemetry-collector"       // the Service
	obsCollectorDS = "opentelemetry-opentelemetry-collector-agent" // the DaemonSet behind it
	// obsCollectors selects every workload that is a telemetry collector: the
	// one of slot 20 and the one FND-203 removed (O1).
	obsCollectors = "app.kubernetes.io/name in (opentelemetry-collector,alloy)"

	obsTenant          = "anonymous"          // the tenant of the metric store and the Alertmanager (O3, O6)
	obsService         = "acceptance-fnd-g19" // service.name of what the check writes
	obsMetric          = "acceptance_fnd_g19_probe"
	obsContainerMetric = "container_memory_working_set_bytes"
	obsAlertName       = "AcceptanceSyntheticAlert"
	obsRunLabel        = "acceptance_run"
	obsRegionLabel     = "acceptance_region"
	obsAlertLife       = 15 * time.Minute // the end the alert is posted with
)

// obsEndpoint is a Service the check forwards to.
type obsEndpoint struct {
	ns, service string
	port        int
}

var (
	obsOTLP  = obsEndpoint{obsCollectorNS, obsCollector, 4318}    // OTLP/HTTP (O5)
	obsMimir = obsEndpoint{"mimir", "mimir-gateway", 80}          // queries and the Alertmanager API
	obsLoki  = obsEndpoint{"loki", "loki", 3100}                  // the log store
	obsTempo = obsEndpoint{"tempo", "tempo", 3200}                // the trace store's query API
	obsBus   = obsEndpoint{"nats-system", "nats-jetstream", 4222} // the bus of the region
)

const (
	obsAlertsPath   = "/alertmanager/api/v2/alerts" // the Alertmanager API behind the gateway
	obsQueryPath    = "/prometheus/api/v1/query"    // an instant query of the metric store
	obsLogQueryPath = "/loki/api/v1/query_range"    // a range query of the log store
	obsTracePath    = "/api/traces/"                // a trace by its id
	obsNATSClient   = `{"verbose":false,"pedantic":false,"headers":true,"name":"sovereign-acceptance-fnd-g19","lang":"go","version":"1","protocol":1}`
)

// obsWaits are the longest waits of the check and the pause between two reads.
type obsWaits struct {
	telemetry time.Duration // until the three signals are found (the clause: five minutes)
	fire      time.Duration // from the post until the firing event
	resolve   time.Duration // from the resolution until the resolved event
	settle    time.Duration // after the resolved event: no further event of the alert
	every     time.Duration // between two reads of a store
	call      time.Duration // one HTTP call, one bus handshake
}

// observabilityCheck is check FND-G19. Tests set its fields.
type observabilityCheck struct {
	kubectl kubectlFunc
	forward forwardFunc
	waits   obsWaits
	now     func() time.Time
}

// The waits of a run. fire: the Alertmanager waits group_wait (30 s) before it
// notifies a new group. resolve: it notifies the resolution at the group's next
// flush, group_interval (5 minutes) after the first notification.
var obsLive = observabilityCheck{kubectl: kube.Region.Run, forward: portForward, now: time.Now,
	waits: obsWaits{telemetry: 5 * time.Minute, fire: 3 * time.Minute, resolve: 7 * time.Minute,
		settle: 15 * time.Second, every: 5 * time.Second, call: 30 * time.Second}}

func init() { RegisterCheck(obsLive) }

func (observabilityCheck) ID() string { return observabilityID }

func (c observabilityCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run knows no region")
	}
	run := strings.ToLower(NewRunID(c.now()))
	n := 0
	step := func(name string, fn func(ev Evidence) error) {
		n++
		checkStep(rec, observabilityID, n, name, fn)
	}
	for _, r := range cc.Regions {
		c.region(ctx, r, run, step)
	}
	return nil
}

// region records the four steps of one region.
func (c observabilityCheck) region(ctx context.Context, r kube.Region, run string, step func(string, func(Evidence) error)) {
	s := &obsSession{c: c, r: r, addrs: map[obsEndpoint]string{}, client: &http.Client{Timeout: c.waits.call}}
	defer s.close()
	step(r.ID+": one collector, the DaemonSet "+obsCollectorNS+"/"+obsCollectorDS+", is Ready on every node, and no other collector runs",
		func(ev Evidence) error { return c.collector(ctx, r, ev) })
	step(fmt.Sprintf("%s: a metric, a log line and a trace written to the collector are found in the metric, log and trace stores within %v", r.ID, c.waits.telemetry),
		func(ev Evidence) error { return c.telemetry(ctx, s, run, ev) })
	step(r.ID+": "+obsContainerMetric+" is in the metric store for every node",
		func(ev Evidence) error { return c.containerMetric(ctx, s, ev) })
	step(r.ID+": a synthetic alert posted to the Alertmanager arrives on the bus as one event that passes the field check, and its resolution as one more",
		func(ev Evidence) error { return c.alert(ctx, s, run, ev) })
}

// nodes names the nodes of a region.
func (c observabilityCheck) nodes(ctx context.Context, r kube.Region) ([]string, error) {
	out, err := c.kubectl(r, ctx, nil, "get", "nodes", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("read the nodes: %v", err)
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("the nodes are not a JSON list: %v", err)
	}
	names := []string{}
	for _, o := range l.Items {
		if name := o.Name(); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, errors.New("the region lists no node")
	}
	slices.Sort(names)
	return names, nil
}

// collector judges step 1.
func (c observabilityCheck) collector(ctx context.Context, r kube.Region, ev Evidence) error {
	nodes, err := c.nodes(ctx, r)
	if err != nil {
		return err
	}
	ev["nodes"] = nodes
	out, err := c.kubectl(r, ctx, nil, "-n", obsCollectorNS, "get", "daemonset", obsCollectorDS, "-o", "json")
	if err != nil {
		return fmt.Errorf("read the DaemonSet %s/%s: %v", obsCollectorNS, obsCollectorDS, err)
	}
	var ds struct {
		Metadata struct {
			Generation int64 `json:"generation"`
		} `json:"metadata"`
		Status struct {
			ObservedGeneration     int64 `json:"observedGeneration"`
			DesiredNumberScheduled int   `json:"desiredNumberScheduled"`
			NumberReady            int   `json:"numberReady"`
			UpdatedNumberScheduled int   `json:"updatedNumberScheduled"`
			NumberAvailable        int   `json:"numberAvailable"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &ds); err != nil {
		return fmt.Errorf("the DaemonSet %s/%s is not JSON: %v", obsCollectorNS, obsCollectorDS, err)
	}
	st := ds.Status
	ev["desired"], ev["ready"], ev["updated"], ev["available"] = st.DesiredNumberScheduled, st.NumberReady, st.UpdatedNumberScheduled, st.NumberAvailable
	switch {
	case st.ObservedGeneration != ds.Metadata.Generation:
		return fmt.Errorf("the DaemonSet %s/%s is observed at generation %d, its spec is at %d", obsCollectorNS, obsCollectorDS, st.ObservedGeneration, ds.Metadata.Generation)
	case st.DesiredNumberScheduled != len(nodes):
		return fmt.Errorf("the DaemonSet %s/%s schedules %d pods on %d nodes, want one on every node", obsCollectorNS, obsCollectorDS, st.DesiredNumberScheduled, len(nodes))
	case st.NumberReady != len(nodes) || st.UpdatedNumberScheduled != len(nodes) || st.NumberAvailable != len(nodes):
		return fmt.Errorf("the DaemonSet %s/%s has %d Ready, %d updated and %d available pods of %d, want all %d", obsCollectorNS, obsCollectorDS,
			st.NumberReady, st.UpdatedNumberScheduled, st.NumberAvailable, len(nodes), len(nodes))
	}
	out, err = c.kubectl(r, ctx, nil, "get", "daemonsets,deployments,statefulsets", "-A", "-l", obsCollectors, "-o", "json")
	if err != nil {
		return fmt.Errorf("read the workloads that are a collector: %v", err)
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return fmt.Errorf("the workloads that are a collector are not a JSON list: %v", err)
	}
	found := []string{}
	for _, o := range l.Items {
		found = append(found, o.Str("kind")+" "+o.Namespace()+"/"+o.Name())
	}
	ev["collectors"] = found
	if want := "DaemonSet " + obsCollectorNS + "/" + obsCollectorDS; len(found) != 1 || found[0] != want {
		return fmt.Errorf("the workloads labelled %q are %v, want only %s", obsCollectors, found, want)
	}
	return nil
}

// obsSession holds the forwards of one region.
type obsSession struct {
	c      observabilityCheck
	r      kube.Region
	addrs  map[obsEndpoint]string
	stops  []func()
	client *http.Client
}

// base is the http address of e, through a forward that the session starts once.
func (s *obsSession) base(ctx context.Context, e obsEndpoint) (string, error) {
	if a, ok := s.addrs[e]; ok {
		return a, nil
	}
	addr, stop, err := s.c.forward(ctx, s.r, e.ns, e.service, e.port)
	if err != nil {
		return "", fmt.Errorf("forward to the Service %s/%s port %d: %v", e.ns, e.service, e.port, err)
	}
	s.stops = append(s.stops, stop)
	s.addrs[e] = addr
	return addr, nil
}

func (s *obsSession) close() {
	for _, stop := range s.stops {
		stop()
	}
}

// call sends one request to e and returns the status and the body. A request
// that gets no answer is an error; it is never sent again.
func (s *obsSession) call(ctx context.Context, e obsEndpoint, method, path string, body []byte) (int, []byte, error) {
	addr, err := s.base(ctx, e)
	if err != nil {
		return 0, nil, err
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("X-Scope-OrgID", obsTenant)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s/%s%s: %v", method, e.ns, e.service, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s/%s%s: read the answer: %v", method, e.ns, e.service, path, err)
	}
	return res.StatusCode, b, nil
}

// obsProbe is what step 2 writes in one region.
type obsProbe struct {
	value          int64  // the gauge sample
	line           string // the log line
	traceID, span  string // the trace (32 hex digits) and the name of its one span
	spanID         string // 16 hex digits
	at             time.Time
	run, regionID  string
	metric, logsQL string // the queries that find them
}

func newObsProbe(run, regionID string, at time.Time) (obsProbe, error) {
	var id [24]byte
	if _, err := rand.Read(id[:]); err != nil {
		return obsProbe{}, err
	}
	return obsProbe{
		value: at.UnixMilli(), at: at, run: run, regionID: regionID,
		line:    fmt.Sprintf("FND-G19 probe log line of run %s in region %s", run, regionID),
		traceID: hex.EncodeToString(id[:16]), spanID: hex.EncodeToString(id[16:]),
		span:   fmt.Sprintf("FND-G19 probe span of run %s in region %s", run, regionID),
		metric: fmt.Sprintf(`%s{%s=%q,%s=%q}`, obsMetric, obsRunLabel, run, obsRegionLabel, regionID),
		logsQL: fmt.Sprintf(`{service_name=%q} |= %q`, obsService, run),
	}, nil
}

// otlp returns the three OTLP/JSON requests: path -> body.
func (p obsProbe) otlp() map[string]any {
	resource := map[string]any{"attributes": []any{obsAttr("service.name", obsService)}}
	scope := map[string]any{"name": "sovereign-acceptance"}
	attrs := []any{obsAttr(obsRunLabel, p.run), obsAttr(obsRegionLabel, p.regionID)}
	t := strconv.FormatInt(p.at.UnixNano(), 10)
	return map[string]any{
		"/v1/metrics": map[string]any{"resourceMetrics": []any{map[string]any{"resource": resource, "scopeMetrics": []any{map[string]any{
			"scope": scope, "metrics": []any{map[string]any{"name": obsMetric, "gauge": map[string]any{"dataPoints": []any{
				map[string]any{"asInt": strconv.FormatInt(p.value, 10), "timeUnixNano": t, "attributes": attrs}}}}}}}}}},
		"/v1/logs": map[string]any{"resourceLogs": []any{map[string]any{"resource": resource, "scopeLogs": []any{map[string]any{
			"scope": scope, "logRecords": []any{map[string]any{"timeUnixNano": t, "observedTimeUnixNano": t, "severityNumber": 9,
				"severityText": "INFO", "body": map[string]any{"stringValue": p.line}, "attributes": attrs}}}}}}},
		"/v1/traces": map[string]any{"resourceSpans": []any{map[string]any{"resource": resource, "scopeSpans": []any{map[string]any{
			"scope": scope, "spans": []any{map[string]any{"traceId": p.traceID, "spanId": p.spanID, "name": p.span, "kind": 1,
				"startTimeUnixNano": t, "endTimeUnixNano": strconv.FormatInt(p.at.Add(time.Millisecond).UnixNano(), 10),
				"attributes": attrs}}}}}}},
	}
}

func obsAttr(k, v string) map[string]any {
	return map[string]any{"key": k, "value": map[string]any{"stringValue": v}}
}

// obsRejected is the number of items an OTLP answer says were rejected.
func obsRejected(body []byte) (int64, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return 0, nil
	}
	var a struct {
		PartialSuccess map[string]json.RawMessage `json:"partialSuccess"`
	}
	if err := json.Unmarshal(body, &a); err != nil {
		return 0, fmt.Errorf("the answer is not OTLP JSON: %v", err)
	}
	var n int64
	for k, v := range a.PartialSuccess {
		if !strings.HasPrefix(k, "rejected") {
			continue
		}
		x, err := strconv.ParseInt(strings.Trim(string(v), `"`), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("partialSuccess.%s is %s, not a count", k, v)
		}
		n += x
	}
	return n, nil
}

// obsWriteScript runs in the dial Pod as `sh -s -- <url> <seconds> <body>`. It
// posts the body as JSON and prints the body of the answer, then on two lines
// of their own the exit code of wget and what wget said, which with -S holds
// the status line of the answer. It judges nothing.
const obsWriteScript = `{ said=$(wget -S -q -O - -T "$2" --header "Content-Type: application/json" --post-data "$3" "$1" 2>&1 1>&3); rc=$?; } 3>&1
echo
echo "write_rc=$rc"
echo "write_said=$(printf '%s' "$said" | tr '\r\n' '  ')"
`

var obsWritten = regexp.MustCompile(`(?s)^(.*)\nwrite_rc=(\d+)\nwrite_said=([^\n]*)\n?$`)
var obsStatusLine = regexp.MustCompile(`HTTP/\d(?:\.\d)? (\d{3})`)

// obsWriteAnswer reads the output of obsWriteScript. A write whose answer has
// no status line, or that wget broke off after a 2xx, is an error.
func obsWriteAnswer(out []byte) (int, []byte, error) {
	m := obsWritten.FindSubmatch(out)
	if m == nil {
		return 0, nil, fmt.Errorf("the dial Pod printed no result: %s", api.Snippet(out))
	}
	l := obsStatusLine.FindSubmatch(m[3])
	if l == nil {
		return 0, nil, fmt.Errorf("no answer (wget ended with %s): %s", m[2], api.Snippet(m[3]))
	}
	status, err := strconv.Atoi(string(l[1]))
	if err != nil {
		return 0, nil, err
	}
	if status/100 == 2 && string(m[2]) != "0" {
		return 0, nil, fmt.Errorf("the answer %d broke off (wget ended with %s): %s", status, m[2], api.Snippet(m[3]))
	}
	return status, m[1], nil
}

// write sends the three requests of a probe to the collector, each once, from
// a dial Pod that it deletes before it returns.
func (c observabilityCheck) write(ctx context.Context, r kube.Region, run string, p obsProbe) (err error) {
	from := DialSource{Namespace: obsWriterNS}
	to := DialTarget{Namespace: obsOTLP.ns, Service: obsOTLP.service, Port: obsOTLP.port}
	d := &Dialer{Kubectl: c.kubectl, Region: r, Run: run}
	defer func() { err = errors.Join(err, d.Stop(ctx)) }()
	if err := d.Start(ctx, []DialSource{from}); err != nil {
		return err
	}
	res, err := d.Dial(ctx, from, to)
	if err != nil {
		return err
	}
	if res.Outcome != DialConnected {
		return fmt.Errorf("the dial from the namespace %s to %s port %d: %s (%s); the control dial: %s",
			from.Namespace, to.Host(), to.Port, res.Outcome, res.Output, res.Control)
	}
	pod := d.pods[from.key()]
	reqs := p.otlp()
	for _, path := range []string{"/v1/metrics", "/v1/logs", "/v1/traces"} {
		body, err := json.Marshal(reqs[path])
		if err != nil {
			return err
		}
		out, err := c.kubectl(r, ctx, strings.NewReader(obsWriteScript), "-n", pod.namespace, "exec", "-i", pod.name, "-c", "dial", "--",
			"sh", "-s", "--", fmt.Sprintf("http://%s:%d%s", to.Host(), to.Port, path), strconv.Itoa(int(c.waits.call.Seconds())), string(body))
		if err != nil {
			return fmt.Errorf("POST %s in %s/%s: %v", path, pod.namespace, pod.name, err)
		}
		status, ans, err := obsWriteAnswer(out)
		if err != nil {
			return fmt.Errorf("POST %s: %v", path, err)
		}
		if status != http.StatusOK {
			return fmt.Errorf("the collector answered POST %s with %d %s, want 200", path, status, api.Snippet(ans))
		}
		if n, err := obsRejected(ans); err != nil || n != 0 {
			return fmt.Errorf("the collector answered POST %s with 200 but rejected %d items %s (%v)", path, n, api.Snippet(ans), err)
		}
	}
	return nil
}

// telemetry judges step 2.
func (c observabilityCheck) telemetry(ctx context.Context, s *obsSession, run string, ev Evidence) error {
	p, err := newObsProbe(run, s.r.ID, c.now())
	if err != nil {
		return err
	}
	ev["value"], ev["line"], ev["trace_id"], ev["span"] = p.value, p.line, p.traceID, p.span
	if err := c.write(ctx, s.r, run, p); err != nil {
		return fmt.Errorf("write to the collector: %w", err)
	}
	written := c.now()
	found := map[string]float64{}
	finders := []struct {
		signal string
		find   func() (bool, string, error)
	}{
		{"metric", func() (bool, string, error) { return c.findMetric(ctx, s, p) }},
		{"log line", func() (bool, string, error) { return c.findLog(ctx, s, p) }},
		{"trace", func() (bool, string, error) { return c.findTrace(ctx, s, p) }},
	}
	_, err = poll(ctx, c.waits.telemetry, c.waits.every, func() (bool, string, error) {
		missing := []string{}
		for _, f := range finders {
			if _, ok := found[f.signal]; ok {
				continue
			}
			done, detail, err := f.find()
			if err != nil {
				return false, "", fmt.Errorf("the %s: %v", f.signal, err)
			}
			if done {
				found[f.signal] = c.now().Sub(written).Seconds()
				continue
			}
			missing = append(missing, f.signal+" ("+detail+")")
		}
		ev["found_after_seconds"] = found
		return len(missing) == 0, "not found yet: " + strings.Join(missing, ", "), nil
	})
	return err
}

// obsVector is the answer of an instant query.
type obsVector struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []any             `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

// query runs an instant query of the metric store.
func (s *obsSession) query(ctx context.Context, q string) (obsVector, error) {
	var v obsVector
	path := obsQueryPath + "?" + url.Values{"query": {q}}.Encode()
	status, body, err := s.call(ctx, obsMimir, http.MethodGet, path, nil)
	if err != nil {
		return v, err
	}
	if status != http.StatusOK {
		return v, fmt.Errorf("the metric store answered the query %s with %d %s, want 200", q, status, api.Snippet(body))
	}
	if err := json.Unmarshal(body, &v); err != nil || v.Status != "success" || v.Data.ResultType != "vector" {
		return v, fmt.Errorf("the metric store answered the query %s with %s, want a vector (%v)", q, api.Snippet(body), err)
	}
	return v, nil
}

// obsSample is the value of one sample of a vector, as the store wrote it.
func obsSample(value []any) string {
	if len(value) != 2 {
		return ""
	}
	v, _ := value[1].(string)
	return v
}

func (c observabilityCheck) findMetric(ctx context.Context, s *obsSession, p obsProbe) (bool, string, error) {
	v, err := s.query(ctx, p.metric)
	if err != nil {
		return false, "", err
	}
	want := strconv.FormatInt(p.value, 10)
	for _, r := range v.Data.Result {
		if got := obsSample(r.Value); got != want {
			return false, "", fmt.Errorf("the query %s returns the value %q, want %s", p.metric, got, want)
		}
	}
	if len(v.Data.Result) == 0 {
		return false, "the query " + p.metric + " returns no sample", nil
	}
	return true, "", nil
}

func (c observabilityCheck) findLog(ctx context.Context, s *obsSession, p obsProbe) (bool, string, error) {
	q := url.Values{"query": {p.logsQL}, "limit": {"100"}, "direction": {"backward"},
		"start": {strconv.FormatInt(p.at.Add(-time.Minute).UnixNano(), 10)},
		"end":   {strconv.FormatInt(c.now().Add(time.Minute).UnixNano(), 10)}}
	status, body, err := s.call(ctx, obsLoki, http.MethodGet, obsLogQueryPath+"?"+q.Encode(), nil)
	if err != nil {
		return false, "", err
	}
	if status != http.StatusOK {
		return false, "", fmt.Errorf("the log store answered the query %s with %d %s, want 200", p.logsQL, status, api.Snippet(body))
	}
	var a struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Values [][]string `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &a); err != nil || a.Status != "success" || a.Data.ResultType != "streams" {
		return false, "", fmt.Errorf("the log store answered the query %s with %s, want streams (%v)", p.logsQL, api.Snippet(body), err)
	}
	lines := []string{}
	for _, st := range a.Data.Result {
		for _, v := range st.Values {
			if len(v) == 2 {
				lines = append(lines, v[1])
			}
		}
	}
	if slices.Contains(lines, p.line) {
		return true, "", nil
	}
	return false, fmt.Sprintf("the query %s returns %d other lines", p.logsQL, len(lines)), nil
}

func (c observabilityCheck) findTrace(ctx context.Context, s *obsSession, p obsProbe) (bool, string, error) {
	status, body, err := s.call(ctx, obsTempo, http.MethodGet, obsTracePath+p.traceID, nil)
	if err != nil {
		return false, "", err
	}
	if status == http.StatusNotFound {
		return false, "the trace store does not hold trace " + p.traceID, nil
	}
	if status != http.StatusOK {
		return false, "", fmt.Errorf("the trace store answered GET %s%s with %d %s, want 200 or 404", obsTracePath, p.traceID, status, api.Snippet(body))
	}
	var t struct {
		Batches []struct {
			ScopeSpans []struct {
				Spans []struct {
					Name string `json:"name"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"batches"`
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return false, "", fmt.Errorf("the trace store answered GET %s%s with %s, not a trace (%v)", obsTracePath, p.traceID, api.Snippet(body), err)
	}
	names := []string{}
	for _, b := range t.Batches {
		for _, ss := range b.ScopeSpans {
			for _, sp := range ss.Spans {
				names = append(names, sp.Name)
			}
		}
	}
	if !slices.Contains(names, p.span) {
		return false, "", fmt.Errorf("the trace %s holds the spans %q, not %q", p.traceID, names, p.span)
	}
	return true, "", nil
}

// containerMetric judges step 3.
func (c observabilityCheck) containerMetric(ctx context.Context, s *obsSession, ev Evidence) error {
	nodes, err := c.nodes(ctx, s.r)
	if err != nil {
		return err
	}
	q := "count by (node) (" + obsContainerMetric + ")"
	v, err := s.query(ctx, q)
	if err != nil {
		return err
	}
	series := map[string]string{}
	for _, r := range v.Data.Result {
		series[r.Metric["node"]] = obsSample(r.Value)
	}
	ev["nodes"], ev["series_by_node"] = nodes, series
	missing := []string{}
	for _, n := range nodes {
		if x, err := strconv.ParseFloat(series[n], 64); err != nil || x < 1 {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the query %s returns no series for the nodes %v", q, missing)
	}
	return nil
}

// obsAlert is the synthetic alert of one region.
type obsAlert struct {
	labels   map[string]string
	summary  string
	startsAt time.Time
}

func (a obsAlert) post(ctx context.Context, s *obsSession, endsAt time.Time) error {
	body, err := json.Marshal([]any{map[string]any{"labels": a.labels, "annotations": map[string]string{"summary": a.summary},
		"startsAt": a.startsAt.Format(time.RFC3339Nano), "endsAt": endsAt.UTC().Format(time.RFC3339Nano)}})
	if err != nil {
		return err
	}
	status, ans, err := s.call(ctx, obsMimir, http.MethodPost, obsAlertsPath, body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("the Alertmanager answered POST %s with %d %s, want 200", obsAlertsPath, status, api.Snippet(ans))
	}
	return nil
}

// ours says whether a message on the subject is an event of the alert, by its
// labels; the field check judges it after that.
func (a obsAlert) ours(msg []byte) bool {
	var e struct {
		Data struct {
			Labels map[string]any `json:"labels"`
		} `json:"data"`
	}
	if json.Unmarshal(msg, &e) != nil {
		return false
	}
	return e.Data.Labels[obsRunLabel] == a.labels[obsRunLabel] && e.Data.Labels[obsRegionLabel] == a.labels[obsRegionLabel]
}

// judge checks one event of the alert against what was posted.
func (a obsAlert) judge(e AlertEvent, state string) error {
	d := e.Data
	switch {
	case d.State != state:
		return fmt.Errorf("the event %s has state %q, want %s", e.ID, d.State, state)
	case d.Name != obsAlertName:
		return fmt.Errorf("the event %s has name %q, want %s", e.ID, d.Name, obsAlertName)
	case !maps.Equal(d.Labels, a.labels):
		return fmt.Errorf("the event %s has the labels %v, want %v", e.ID, d.Labels, a.labels)
	case d.Summary != a.summary:
		return fmt.Errorf("the event %s has summary %q, want %q", e.ID, d.Summary, a.summary)
	case d.Severity != a.labels["severity"]:
		return fmt.Errorf("the event %s has severity %q, want %q", e.ID, d.Severity, a.labels["severity"])
	case d.Organization != "" || e.Subject != "":
		return fmt.Errorf("the event %s names the Organization %q (subject %q), want a platform alert", e.ID, d.Organization, e.Subject)
	case !strings.HasPrefix(e.Source, "alert-relay/") || !strings.HasSuffix(e.Source, "/"+d.Cluster):
		return fmt.Errorf("the event %s has source %q, want alert-relay/<fqdn>/%s", e.ID, e.Source, d.Cluster)
	}
	if t, _ := time.Parse(time.RFC3339Nano, d.StartsAt); !t.Equal(a.startsAt) {
		return fmt.Errorf("the event %s has startsAt %s, want %s", e.ID, d.StartsAt, a.startsAt.Format(time.RFC3339Nano))
	}
	return nil
}

// alert judges step 4.
func (c observabilityCheck) alert(ctx context.Context, s *obsSession, run string, ev Evidence) error {
	busAddr, err := s.base(ctx, obsBus)
	if err != nil {
		return err
	}
	sub, err := natsSubscribe(ctx, busAddr, AlertSubject, c.waits.call)
	if err != nil {
		return fmt.Errorf("subscribe to %s on the bus %s/%s: %v", AlertSubject, obsBus.ns, obsBus.service, err)
	}
	defer sub.close()
	a := obsAlert{
		labels: map[string]string{"alertname": obsAlertName, obsRunLabel: run, obsRegionLabel: s.r.ID,
			"severity": "info", "synthetic": "true"},
		summary:  fmt.Sprintf("Synthetic alert of check %s, run %s, region %s", observabilityID, run, s.r.ID),
		startsAt: c.now().UTC().Truncate(time.Second),
	}
	ev["labels"] = a.labels
	if err := a.post(ctx, s, a.startsAt.Add(obsAlertLife)); err != nil {
		return fmt.Errorf("raise the alert: %v", err)
	}
	resolved := false
	defer func() { // the alert never stays firing because a step failed
		if !resolved {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.waits.call)
			defer cancel()
			_ = a.post(cleanup, s, c.now())
		}
	}()
	posted := c.now()
	firing, err := c.nextEvent(ctx, sub, a, c.waits.fire, "the firing event")
	if err != nil {
		return err
	}
	if err := a.judge(firing, "firing"); err != nil {
		return err
	}
	ev["fired_after_seconds"], ev["alert_id"], ev["source"], ev["cluster"] = c.now().Sub(posted).Seconds(), firing.Data.AlertID, firing.Source, firing.Data.Cluster
	ev["events"] = []string{firing.ID}
	if err := a.post(ctx, s, c.now()); err != nil {
		return fmt.Errorf("resolve the alert: %v", err)
	}
	resolved = true
	ended := c.now()
	res, err := c.nextEvent(ctx, sub, a, c.waits.resolve, "the resolved event")
	if err != nil {
		return err
	}
	ev["events"] = []string{firing.ID, res.ID}
	if res.Data.State == "firing" {
		return fmt.Errorf("a second firing event %s arrived before the resolved event, want one", res.ID)
	}
	if err := a.judge(res, "resolved"); err != nil {
		return err
	}
	if res.Data.AlertID != firing.Data.AlertID {
		return fmt.Errorf("the resolved event %s has alertId %q, the firing event %q", res.ID, res.Data.AlertID, firing.Data.AlertID)
	}
	ev["resolved_after_seconds"] = c.now().Sub(ended).Seconds()
	if extra, err := c.nextEvent(ctx, sub, a, c.waits.settle, "a further event"); err == nil {
		return fmt.Errorf("a third event %s (state %s) arrived within %v of the resolved event, want one firing and one resolved", extra.ID, extra.Data.State, c.waits.settle)
	} else if !errors.Is(err, errObsNoEvent) {
		return err
	}
	return nil
}

// errObsNoEvent: no event of the alert arrived within the wait.
var errObsNoEvent = errors.New("no event of the alert arrived")

// nextEvent waits up to wait for the next message of the alert and judges it
// with the field check. Messages of other alerts are passed over.
func (c observabilityCheck) nextEvent(ctx context.Context, sub *natsSub, a obsAlert, wait time.Duration, what string) (AlertEvent, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return AlertEvent{}, ctx.Err()
		case <-timer.C:
			return AlertEvent{}, fmt.Errorf("%w: %s did not arrive on %s within %v", errObsNoEvent, what, AlertSubject, wait)
		case err := <-sub.errc:
			return AlertEvent{}, fmt.Errorf("the bus: %v", err)
		case msg := <-sub.msgs:
			if !a.ours(msg) {
				continue
			}
			e, err := CheckAlertEvent(msg)
			if err != nil {
				return AlertEvent{}, fmt.Errorf("an event of the alert fails the field check: %v: %s", err, api.Snippet(msg))
			}
			return e, nil
		}
	}
}

// natsSub is one subscription to one subject over the NATS client protocol.
type natsSub struct {
	conn net.Conn
	mu   sync.Mutex // writes
	msgs chan []byte
	errc chan error
	done chan struct{} // closed by close: the reader stops delivering
	once sync.Once
}

// natsSubscribe connects to the bus at addr, subscribes to subject and returns
// once the server has answered the PING after SUB, so that every message
// published after it is delivered. A server that asks for a credential is
// refused: the check has none.
func natsSubscribe(ctx context.Context, addr, subject string, wait time.Duration) (*natsSub, error) {
	d := net.Dialer{Timeout: wait}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &natsSub{conn: conn, msgs: make(chan []byte, 64), errc: make(chan error, 1), done: make(chan struct{})}
	r := bufio.NewReader(conn)
	if err := s.handshake(r, subject, wait); err != nil {
		_ = conn.Close()
		return nil, err
	}
	go s.read(r)
	return s, nil
}

func (s *natsSub) handshake(r *bufio.Reader, subject string, wait time.Duration) error {
	_ = s.conn.SetDeadline(time.Now().Add(wait))
	defer func() { _ = s.conn.SetDeadline(time.Time{}) }()
	line, err := r.ReadString('\n')
	if err != nil {
		return fmt.Errorf("read INFO: %v", err)
	}
	info, ok := strings.CutPrefix(strings.TrimSpace(line), "INFO ")
	if !ok {
		return fmt.Errorf("the server greeted with %q, want INFO", strings.TrimSpace(line))
	}
	var i struct {
		AuthRequired bool `json:"auth_required"`
	}
	if err := json.Unmarshal([]byte(info), &i); err != nil {
		return fmt.Errorf("INFO is not JSON: %v", err)
	}
	if i.AuthRequired {
		return errors.New("the server asks for a credential, and the check has none")
	}
	if err := s.write("CONNECT " + obsNATSClient + "\r\nSUB " + subject + " 1\r\nPING\r\n"); err != nil {
		return err
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return fmt.Errorf("wait for PONG: %v", err)
		}
		switch l := strings.TrimSpace(line); {
		case l == "PONG":
			return nil
		case l == "PING":
			if err := s.write("PONG\r\n"); err != nil {
				return err
			}
		case strings.HasPrefix(l, "-ERR"):
			return fmt.Errorf("the server refused the subscription: %s", l)
		}
	}
}

func (s *natsSub) write(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.conn.Write([]byte(text))
	return err
}

// read delivers every MSG and HMSG payload until the connection ends.
func (s *natsSub) read(r *bufio.Reader) {
	fail := func(err error) {
		select {
		case s.errc <- err:
		default:
		}
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			fail(err)
			return
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "PING":
			if err := s.write("PONG\r\n"); err != nil {
				fail(err)
				return
			}
			continue
		case "-ERR":
			fail(errors.New(strings.TrimSpace(line)))
			return
		case "MSG", "HMSG":
		default:
			continue
		}
		// MSG <subject> <sid> [reply-to] <bytes>
		// HMSG <subject> <sid> [reply-to] <header bytes> <total bytes>
		n, hdr, total := len(f), 0, 0
		if (f[0] == "MSG" && n != 4 && n != 5) || (f[0] == "HMSG" && n != 5 && n != 6) {
			fail(fmt.Errorf("the server sent %q, not a message", strings.TrimSpace(line)))
			return
		}
		total, err = strconv.Atoi(f[n-1])
		if err == nil && f[0] == "HMSG" {
			hdr, err = strconv.Atoi(f[n-2])
		}
		if err != nil || hdr < 0 || total < hdr {
			fail(fmt.Errorf("the server sent %q, not a message", strings.TrimSpace(line)))
			return
		}
		buf := make([]byte, total+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			fail(err)
			return
		}
		select {
		case s.msgs <- buf[hdr:total]:
		case <-s.done:
			return
		}
	}
}

func (s *natsSub) close() {
	s.once.Do(func() { close(s.done) })
	_ = s.conn.Close()
}
