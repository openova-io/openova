package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Endpoints as Hubble prints them (-o jsonpb, the field names of the proto).
const (
	alloy   = `{"ID":311,"identity":40211,"cluster_name":"region-a","namespace":"alloy","labels":["k8s:io.cilium.k8s.policy.serviceaccount=alloy","k8s:app=collector","k8s:io.cilium.k8s.policy.cluster=region-a","k8s:app.kubernetes.io/name=alloy","k8s:io.kubernetes.pod.namespace=alloy","k8s:io.cilium.k8s.namespace.labels.openova.io/tier=platform"],"pod_name":"alloy-7xk2p","workloads":[{"name":"alloy","kind":"DaemonSet"}]}`
	loki    = `{"ID":502,"identity":40388,"cluster_name":"region-a","namespace":"loki","labels":["k8s:app=loki","k8s:io.kubernetes.pod.namespace=loki"],"pod_name":"loki-0","workloads":[{"name":"loki","kind":"StatefulSet"}]}`
	lokiB   = `{"identity":40388,"cluster_name":"region-b","namespace":"loki","labels":["k8s:app=loki","k8s:io.kubernetes.pod.namespace=loki"],"pod_name":"loki-1"}`
	lokiNC  = `{"ID":502,"identity":40388,"namespace":"loki","labels":["k8s:app=loki","k8s:io.kubernetes.pod.namespace=loki"],"pod_name":"loki-0"}`
	velero  = `{"ID":77,"identity":40999,"cluster_name":"region-a","namespace":"velero","labels":["k8s:io.kubernetes.pod.namespace=velero"],"pod_name":"velero-5d9f-abcde","workloads":[{"name":"velero","kind":"Deployment"}]}`
	bare    = `{"ID":78,"identity":41000,"cluster_name":"region-a","namespace":"reloader","labels":["k8s:io.kubernetes.pod.namespace=reloader"],"pod_name":"reloader-x"}`
	apisrv  = `{"identity":7,"labels":["reserved:host","reserved:kube-apiserver"]}`
	world   = `{"identity":2,"labels":["reserved:world"]}`
	world4  = `{"identity":9,"labels":["cidr:203.0.113.10/32","reserved:world-ipv4"]}`
	unknown = `{"identity":16777217,"labels":["k8s:foo=bar"]}`
)

const (
	tcp3100 = `{"TCP":{"source_port":41234,"destination_port":3100,"flags":{"SYN":true}}}`
	tcp443  = `{"TCP":{"source_port":50112,"destination_port":443,"flags":{"SYN":true}}}`
	udp53   = `{"UDP":{"source_port":40000,"destination_port":53}}`
	icmp8   = `{"ICMPv4":{"type":8}}`
)

// flow is one line of hubble observe -o jsonpb. extra is added to the flow object.
func flow(at, verdict, dir, src, dst, l4, extra string) string {
	l4part := ""
	if l4 != "" {
		l4part = `"l4":` + l4 + `,`
	}
	return fmt.Sprintf(`{"flow":{"time":"%s","uuid":"5b1e","verdict":"%s","IP":{"source":"10.0.1.5","destination":"203.0.113.10","ipVersion":"IPv4"},%s"source":%s,"destination":%s,"Type":"L3_L4","node_name":"region-a/w1","event_type":{"type":5},"traffic_direction":"%s","is_reply":false%s},"node_name":"region-a/w1","time":"%s"}`,
		at, verdict, l4part, src, dst, dir, extra, at)
}

const (
	t0   = "2026-12-01T10:00:00.123456789Z"
	tMid = "2026-12-01T22:00:00Z"
	t24  = "2026-12-02T10:00:00.123456789Z" // exactly 24 hours after t0
	tLow = "2026-12-02T09:59:00.123456789Z" // one minute short of 24 hours
	tEnd = "2026-12-02T10:30:00.987654321Z" // the last flow of region b
	conn = `{"node_status":{"state_change":"NODE_CONNECTED","node_names":["a-w1"]},"time":"2026-12-01T10:00:00Z"}`
	gone = `{"node_status":{"state_change":"NODE_UNAVAILABLE","node_names":["b-w2"],"message":"timeout"},"time":"2026-12-01T12:00:00Z"}`
	lost = `{"lost_events":{"source":"PERF_EVENT_RING_BUFFER","num_events_lost":"12","cpu":3},"time":"2026-12-01T12:00:00Z"}`
)

// regionA and regionB hold every row form; regionB (the same flows on a node
// of the other region) repeats one flow of regionA.
var regionA = []string{
	conn,
	flow(t0, "AUDIT", "EGRESS", alloy, loki, tcp3100, ""),
	flow(tMid, "AUDIT", "INGRESS", alloy, loki, tcp3100, ""),
	flow(tMid, "AUDIT", "EGRESS", alloy, loki, tcp3100, `,"is_reply":true`),
	flow(tMid, "AUDIT", "EGRESS", alloy, lokiB, tcp3100, ""),
	flow(tMid, "AUDIT", "EGRESS", velero, apisrv, tcp443, ""),
	flow(tMid, "AUDIT", "EGRESS", velero, world, tcp443, `,"destination_names":["storage.example.net","backup.example.net."]`),
	flow(t24, "AUDIT", "EGRESS", bare, world4, udp53, ""),
}

var regionB = strings.Split(strings.NewReplacer(`"region-a/w1"`, `"region-b/w2"`, `"cluster_name":"region-a"`, `"cluster_name":"region-b"`).Replace(strings.Join([]string{
	"",
	flow(t0, "AUDIT", "EGRESS", alloy, loki, tcp3100, ""),
	flow(tMid, "AUDIT", "INGRESS", world, velero, icmp8, ""),
	flow(tEnd, "AUDIT", "EGRESS", alloy, loki, tcp3100, ""),
}, "\n")), "\n")

// want is the report of regionA and regionB, written by hand from the flows above.
const want = `[
  {"source":"alloy","sourceKind":"namespace","sourceApp":"alloy","sourceLabels":"app.kubernetes.io/name=alloy,app=collector,io.cilium.k8s.namespace.labels.openova.io/tier=platform,io.cilium.k8s.policy.serviceaccount=alloy","direction":"egress","destination":"loki","destinationKind":"namespace","destinationLabels":"app=loki","crossRegion":false,"port":3100,"protocol":"TCP","count":3},
  {"source":"alloy","sourceKind":"namespace","sourceApp":"alloy","sourceLabels":"app.kubernetes.io/name=alloy,app=collector,io.cilium.k8s.namespace.labels.openova.io/tier=platform,io.cilium.k8s.policy.serviceaccount=alloy","direction":"egress","destination":"loki","destinationKind":"namespace","destinationLabels":"app=loki","crossRegion":true,"port":3100,"protocol":"TCP","count":1},
  {"source":"alloy","sourceKind":"namespace","sourceApp":"alloy","sourceLabels":"app.kubernetes.io/name=alloy,app=collector,io.cilium.k8s.namespace.labels.openova.io/tier=platform,io.cilium.k8s.policy.serviceaccount=alloy","direction":"ingress","destination":"loki","destinationKind":"namespace","destinationLabels":"app=loki","crossRegion":false,"port":3100,"protocol":"TCP","count":1},
  {"source":"reloader","sourceKind":"namespace","sourceApp":"","sourceLabels":"","direction":"egress","destination":"203.0.113.10","destinationKind":"address","destinationLabels":"","crossRegion":false,"port":53,"protocol":"UDP","count":1},
  {"source":"velero","sourceKind":"namespace","sourceApp":"velero","sourceLabels":"","direction":"egress","destination":"backup.example.net","destinationKind":"dns","destinationLabels":"","crossRegion":false,"port":443,"protocol":"TCP","count":1},
  {"source":"velero","sourceKind":"namespace","sourceApp":"velero","sourceLabels":"","direction":"egress","destination":"kube-apiserver","destinationKind":"entity","destinationLabels":"","crossRegion":false,"port":443,"protocol":"TCP","count":1},
  {"source":"world","sourceKind":"entity","sourceApp":"","sourceLabels":"","direction":"ingress","destination":"velero","destinationKind":"namespace","destinationLabels":"","crossRegion":false,"port":8,"protocol":"ICMPv4","count":1}
]
`

func write(t *testing.T, dir, name, text string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func lines(l []string) string { return strings.Join(l, "\n") + "\n" }

func TestReport(t *testing.T) {
	dir := t.TempDir()
	a := write(t, dir, "raw-a.json", lines(regionA))
	b := write(t, dir, "raw-b.json", lines(regionB))
	ns := write(t, dir, "namespaces.txt", "alloy\nloki\n\nvelero\nreloader\n")
	nodes := write(t, dir, "nodes.txt", "w1\nw2\n")
	out := filepath.Join(dir, "flows.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-namespaces", ns, "-nodes", nodes, "-out", out, a, b}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, want 0; stderr:\n%s", code, stderr.String())
	}
	got, err := os.ReadFile(out) // #nosec G304 -- the report the test wrote in its own folder
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("report:\n%s\nwant:\n%s", got, want)
	}
	for _, line := range []string{
		a + ": 6 flows, 1 replies left out, 24h0m0s from 2026-12-01T10:00:00Z to 2026-12-02T10:00:00Z",
		b + ": 3 flows, 0 replies left out, 24h30m0s from 2026-12-01T10:00:00Z to 2026-12-02T10:30:00Z",
		"wrote " + out + ": 7 rows from 9 flows",
	} {
		if !strings.Contains(stdout.String(), line+"\n") {
			t.Errorf("stdout lacks %q:\n%s", line, stdout.String())
		}
	}
}

func TestApp(t *testing.T) {
	for _, c := range []struct {
		labels    []string
		workloads []string
		want      string
	}{
		{[]string{"k8s:app=b", "k8s:app.kubernetes.io/name=a", "k8s:k8s-app=c"}, []string{"w"}, "a"},
		{[]string{"k8s:k8s-app=c", "k8s:app=b"}, []string{"w"}, "b"},
		{[]string{"k8s:k8s-app=c"}, []string{"w"}, "c"},
		{[]string{"k8s:io.kubernetes.pod.namespace=x"}, []string{"w", "v"}, "w"},
		{[]string{"k8s:io.kubernetes.pod.namespace=x"}, nil, ""},
	} {
		e := &endpoint{Namespace: "x", Labels: c.labels}
		for _, w := range c.workloads {
			e.Workloads = append(e.Workloads, struct {
				Name string `json:"name"`
			}{w})
		}
		if got := app(e); got != c.want {
			t.Errorf("app(%v, %v) = %q, want %q", c.labels, c.workloads, got, c.want)
		}
	}
}

// TestRefusals: each input the report cannot stand on is refused, with its
// exit code and reason, and no report is written.
func TestRefusals(t *testing.T) {
	good := flow(t0, "AUDIT", "EGRESS", alloy, loki, tcp3100, "")
	late := flow(t24, "AUDIT", "EGRESS", alloy, loki, tcp3100, "")
	for _, c := range []struct {
		name  string
		raw   []string
		ns    string
		nodes string
		args  []string
		code  int
		cause string
	}{
		{"span", []string{good, flow(tLow, "AUDIT", "EGRESS", alloy, loki, tcp3100, "")}, "alloy\n", "w1\n", nil, 1,
			"span: RAW: the flows span 23h59m0s, less than 24h0m0s: the capture did not follow the whole run: start it with --follow before the suite"},
		{"lost", []string{good, lost, late}, "alloy\n", "w1\n", nil, 1, "lost: RAW: 1 reports of lost events"},
		{"node", []string{conn, good, gone, late}, "alloy\n", "w1\n", nil, 1, "node: RAW: not connected: b-w2 (NODE_UNAVAILABLE)"},
		{"capture", []string{good, late}, "alloy\n", "w1\nw3\nw2\n", nil, 1,
			"capture: no line of any input file names w3, w2: the flows of these nodes are missing"},
		{"namespace", []string{good, late}, "alloy\nloki\nvelero\ngrafana\n", "w1\n", nil, 1,
			"namespace: no row has velero, grafana as its source or destination"},
		{"only replies", []string{conn, flow(t0, "AUDIT", "EGRESS", alloy, loki, tcp3100, `,"is_reply":true`)}, "alloy\n", "w1\n", nil, 1,
			"empty: RAW holds no flow"},
		{"empty file", []string{}, "alloy\n", "w1\n", nil, 1, "empty: RAW holds no flow"},
		{"verdict", []string{good, flow(t24, "DROPPED", "EGRESS", alloy, loki, tcp3100, "")}, "alloy\n", "w1\n", nil, 2,
			`RAW: line 2: verdict "DROPPED", not AUDIT`},
		{"direction", []string{flow(t0, "AUDIT", "TRAFFIC_DIRECTION_UNKNOWN", alloy, loki, tcp3100, "")}, "alloy\n", "w1\n", nil, 2,
			`line 1: traffic_direction "TRAFFIC_DIRECTION_UNKNOWN", not INGRESS or EGRESS`},
		{"time", []string{flow("", "AUDIT", "EGRESS", alloy, loki, tcp3100, "")}, "alloy\n", "w1\n", nil, 2,
			`line 1: the flow has no time it can read ("")`},
		{"layer 4", []string{flow(t0, "AUDIT", "EGRESS", alloy, loki, "", "")}, "alloy\n", "w1\n", nil, 2,
			"line 1: the flow has no layer 4 protocol"},
		{"endpoint", []string{flow(t0, "AUDIT", "EGRESS", alloy, unknown, tcp443, "")}, "alloy\n", "w1\n", nil, 2,
			"line 1: destination: identity 16777217 has neither a namespace nor a reserved entity label"},
		{"source", []string{flow(t0, "AUDIT", "INGRESS", unknown, alloy, tcp443, "")}, "alloy\n", "w1\n", nil, 2,
			"line 1: source: identity 16777217 has neither"},
		{"cluster", []string{good, flow(t24, "AUDIT", "EGRESS", alloy, lokiNC, tcp3100, "")}, "alloy\n", "w1\n", nil, 2,
			"RAW: line 2: destination: identity 40388 of namespace loki has no cluster_name"},
		{"world without address", []string{strings.Replace(flow(t0, "AUDIT", "EGRESS", alloy, world, tcp443, ""), `"destination":"203.0.113.10"`, `"destination":""`, 1)},
			"alloy\n", "w1\n", nil, 2, "line 1: destination: world, with neither a DNS name nor an address"},
		{"no endpoints", []string{`{"flow":{"time":"` + t0 + `","verdict":"AUDIT","traffic_direction":"EGRESS","l4":` + tcp443 + `}}`}, "alloy\n", "w1\n", nil, 2,
			"line 1: the flow has no source or no destination endpoint"},
		{"other line", []string{good, `{"node_name":"region-a/w1","time":"` + t0 + `"}`}, "alloy\n", "w1\n", nil, 2,
			"line 2: neither a flow, a node status nor lost events"},
		{"not json", []string{good, `{"flow":`}, "alloy\n", "w1\n", nil, 2, "RAW: line 2: "},
		{"trailing text", []string{good, late + ` trailing`}, "alloy\n", "w1\n", nil, 2, "RAW: line 2: invalid character 't' after top-level value"},
		{"no namespaces", []string{good, late}, "\n \n", "w1\n", nil, 2, "names no namespace"},
		{"no nodes", []string{good, late}, "alloy\n", "\n \n", nil, 2, "names no node"},
		{"usage", []string{good, late}, "alloy\n", "w1\n", []string{"-out", "OUT", "RAW"}, 2, "usage: summarise-audit-flows -namespaces F -nodes N -out O "},
		{"no -nodes", []string{good, late}, "alloy\n", "w1\n", []string{"-namespaces", "NS", "-out", "OUT", "RAW"}, 2, "usage:"},
		{"no input", []string{good, late}, "alloy\n", "w1\n", []string{"-namespaces", "NS", "-nodes", "NODES", "-out", "OUT"}, 2, "usage:"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			raw := write(t, dir, "raw.json", lines(c.raw))
			ns := write(t, dir, "ns.txt", c.ns)
			nodes := write(t, dir, "nodes.txt", c.nodes)
			out := filepath.Join(dir, "flows.json")
			args := []string{"-namespaces", ns, "-nodes", nodes, "-out", out, raw}
			if c.args != nil {
				args = nil
				for _, a := range c.args {
					args = append(args, strings.NewReplacer("RAW", raw, "NODES", nodes, "NS", ns, "OUT", out).Replace(a))
				}
			}
			var stdout, stderr bytes.Buffer
			code := run(args, &stdout, &stderr)
			if code != c.code {
				t.Errorf("exit %d, want %d; stderr:\n%s", code, c.code, stderr.String())
			}
			if cause := strings.ReplaceAll(c.cause, "RAW", raw); !strings.Contains(stderr.String(), cause) {
				t.Errorf("stderr lacks %q:\n%s", cause, stderr.String())
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Errorf("a refused run wrote %s (stat: %v)", out, err)
			}
		})
	}
}

// TestRefusalsCanPass: the inputs of TestRefusals differ from a passing input
// only in their cause; without it each one passes, so no refusal comes from
// another part of the fixture.
func TestRefusalsCanPass(t *testing.T) {
	dir := t.TempDir()
	raw := write(t, dir, "raw.json", lines([]string{conn, flow(t0, "AUDIT", "EGRESS", alloy, loki, tcp3100, ""),
		flow(t24, "AUDIT", "EGRESS", alloy, loki, tcp3100, "")}))
	ns := write(t, dir, "ns.txt", "alloy\nloki\n")
	nodes := write(t, dir, "nodes.txt", "w1\n")
	out := filepath.Join(dir, "flows.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-namespaces", ns, "-nodes", nodes, "-out", out, raw}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, want 0; stderr:\n%s", code, stderr.String())
	}
	got, err := os.ReadFile(out) // #nosec G304 -- the report the test wrote in its own folder
	if err != nil {
		t.Fatal(err)
	}
	const one = "[\n" + `  {"source":"alloy","sourceKind":"namespace","sourceApp":"alloy","sourceLabels":"app.kubernetes.io/name=alloy,app=collector,io.cilium.k8s.namespace.labels.openova.io/tier=platform,io.cilium.k8s.policy.serviceaccount=alloy","direction":"egress","destination":"loki","destinationKind":"namespace","destinationLabels":"app=loki","crossRegion":false,"port":3100,"protocol":"TCP","count":2}` + "\n]\n"
	if string(got) != one {
		t.Errorf("report:\n%s\nwant:\n%s", got, one)
	}
}
