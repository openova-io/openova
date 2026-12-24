package adapters

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// detection is the detection lab test CMP-S2 captured from the side-car (run
// 4, stream sequence 4), with the Pod renamed to the Pod of resolver() and
// one null output field added: a detection of rule "Read sensitive file
// untrusted" whose output line and proc.cmdline hold the command line.
const detection = `{"uuid":"5c0f1d2e-0000-4000-8000-000000000004",
 "output":"04:25:13.311063318: Warning Sensitive file opened for reading by non-trusted program | file=/etc/shadow command=cat /etc/shadow",
 "priority":"Warning","rule":"Read sensitive file untrusted","time":"2026-11-13T04:25:13.311063318Z",
 "output_fields":{"container.id":"b448b29355f7","container.image.repository":"docker.io/falcosecurity/falco",
  "container.image.tag":"0.43.1","container.name":"reader","evt.time":1794543913311063318,"evt.type":"openat",
  "fd.name":"/etc/shadow","k8s.ns.name":"ns","k8s.pod.name":"web-1-a",
  "proc.aname[2]":null,"proc.cmdline":"cat /etc/shadow","proc.exepath":"/usr/bin/busybox","proc.name":"cat",
  "proc.pname":"containerd-shim","proc.tty":0,"user.loginuid":-1,"user.name":"root","user.uid":0},
 "source":"syscall","tags":["","T1555","container","filesystem","mitre_credential_access"],"hostname":"node-1"}`

// metrics is the sensor's periodic metrics event as the side-car publishes it.
const metrics = `{"uuid":"5c0f1d2e-0000-4000-8000-000000000005","output":"Falco metrics snapshot","priority":"Informational",
 "rule":"Falco internal: metrics snapshot","time":"2026-11-13T05:00:00.000001Z",
 "output_fields":{"falco.version":"0.43.1","falco.cpu_usage_perc":1.5,"scap.n_evts":123456},
 "source":"internal","tags":[""],"hostname":"node-1"}`

// event is a detection of rule on the Pod pod of namespace ns, at t, by proc.
func event(rule, priority, ns, pod, proc string, t time.Time) string {
	return fmt.Sprintf(`{"uuid":"u","output":"o","priority":%q,"rule":%q,"time":%q,"output_fields":{"k8s.ns.name":%q,"k8s.pod.name":%q,"proc.name":%q,"user.name":%q,"evt.type":"execve","fd.name":null},"source":"syscall","tags":[""],"hostname":"n"}`,
		priority, rule, t.Format(time.RFC3339Nano), ns, pod, proc, proc+"-user")
}

func TestRuntimeEventSchemaHoldsTheCapturedPayloads(t *testing.T) {
	c := jsonschema.NewCompiler()
	c.AssertFormat = true
	schema, err := c.Compile("runtime_event.schema.json")
	if err != nil {
		t.Fatalf("compile the schema: %v", err)
	}
	valid := func(body string) error {
		var v any
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatalf("fixture is not JSON: %v", err)
		}
		return schema.Validate(v)
	}
	for name, body := range map[string]string{"detection": detection, "metrics event": metrics} {
		if err := valid(body); err != nil {
			t.Errorf("the captured %s does not hold the schema: %v", name, err)
		}
	}
	for name, body := range map[string]string{
		"no hostname":            strings.Replace(metrics, `,"hostname":"node-1"`, "", 1),
		"a priority in capitals": strings.Replace(metrics, `"Informational"`, `"INFORMATIONAL"`, 1),
		"a time that is no time": strings.Replace(metrics, `2026-11-13T05:00:00.000001Z`, `yesterday`, 1),
		"an object as a field":   strings.Replace(metrics, `"scap.n_evts":123456`, `"scap.n_evts":{"n":1}`, 1),
	} {
		if valid(body) == nil {
			t.Errorf("a payload with %s holds the schema: the schema cannot fail", name)
		}
	}
}

func TestRuntimeDecodeKeepsTheKeptFieldsOnly(t *testing.T) {
	ev, err := DecodeRuntimeEvent([]byte(detection))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := RuntimeEvent{Rule: "Read sensitive file untrusted", Priority: "warning", Time: time.Date(2026, 11, 13, 4, 25, 13, 311063318, time.UTC),
		Namespace: "ns", Pod: "web-1-a", Container: "reader", ImageRepository: "docker.io/falcosecurity/falco",
		ImageTag: "0.43.1", User: "root", Proc: "cat", EvtType: "openat", FdName: "/etc/shadow",
		Tags: []string{"T1555", "container", "filesystem", "mitre_credential_access"}}
	if !reflect.DeepEqual(ev, want) {
		t.Fatalf("decoded\n%+v\nwant\n%+v", ev, want)
	}
	// A number is kept as its text: an integer above 2^53 is not changed by float64.
	if got, err := fieldText(json.RawMessage(`1794543913311063318`)); err != nil || got != "1794543913311063318" {
		t.Errorf("fieldText of a 19-digit integer = %q, %v", got, err)
	}
	if _, err := fieldText(json.RawMessage(`{"a":1}`)); err == nil {
		t.Error("fieldText of an object gave no error")
	}
}

func TestRuntimeDecodeRefusesWhatIsNoEvent(t *testing.T) {
	for name, body := range map[string]string{
		"no rule":          strings.Replace(metrics, `"rule":"Falco internal: metrics snapshot",`, "", 1),
		"unknown priority": strings.Replace(metrics, `"Informational"`, `"Loud"`, 1),
		"no time":          strings.Replace(metrics, `"time":"2026-11-13T05:00:00.000001Z",`, "", 1),
		"a bad time":       strings.Replace(metrics, `2026-11-13T05:00:00.000001Z`, `13 Nov`, 1),
		"not JSON":         "{",
	} {
		if _, err := DecodeRuntimeEvent([]byte(body)); err == nil {
			t.Errorf("%s: decoded without an error", name)
		}
	}
}

// changes records the scopes of the subjects of every change the runtime read model reports.
type changes []string

func (c *changes) add(ch RuntimeChange) {
	for _, s := range scopesOf(ch.Subjects) {
		*c = append(*c, ch.Cluster+" "+s.Scope+" "+s.ID)
	}
}

func TestRuntimeACommandLineInTheEventIsAbsentFromTheRow(t *testing.T) {
	if !strings.Contains(detection, "cat /etc/shadow") || !strings.Contains(detection, "/usr/bin/busybox") {
		t.Fatal("the fixture holds no command line: the test cannot fail")
	}
	rt := NewRuntime(func() string { return "c" }, heldResolver(), nil)
	rt.handle([]byte(detection), nil)
	fs := rt.Findings()
	if len(fs) != 1 {
		t.Fatalf("findings %+v, want one", fs)
	}
	b, _ := json.Marshal(fs)
	for _, secret := range []string{"cat /etc/shadow", "/usr/bin/busybox", "containerd-shim", "Sensitive file opened", "b448b29355f7"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("the finding holds %q, a field that is not kept: %s", secret, b)
		}
	}
}

func TestRuntimeAggregatesByTopOwnerAndRule(t *testing.T) {
	var seen changes
	rt := NewRuntime(func() string { return "c" }, heldResolver(), seen.add)
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	rt.Now, rt.Rules = func() time.Time { return t0.Add(time.Hour) }, rules
	for i, body := range []string{
		event("Terminal shell in container", "Notice", "ns", "web-1-a", "sh", t0.Add(2*time.Minute)),
		event("Terminal shell in container", "Warning", "ns", "web-1-a", "bash", t0.Add(5*time.Minute)),
		event("Terminal shell in container", "Notice", "ns", "web-1-a", "zsh", t0), // older than the others: it does not move runsAs
		event("Read sensitive file untrusted", "Warning", "ns", "bare", "cat", t0.Add(time.Minute)),
		metrics,
		strings.Replace(event("Launch privileged container", "Critical", "ns", "x", "p", t0.Add(7*time.Minute)), `"k8s.ns.name":"ns","k8s.pod.name":"x"`, `"k8s.ns.name":null,"k8s.pod.name":null`, 1),
	} {
		ev, err := DecodeRuntimeEvent([]byte(body))
		if err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
		rt.Add(ev)
	}
	got := map[string]compliance.RuntimeFinding{}
	for _, f := range rt.Findings() {
		got[f.Subject.Kind+"/"+f.Subject.Name+" "+f.Rule] = f
	}
	shell := got["Deployment/web Terminal shell in container"]
	if len(got) != 2 || shell.Events != 3 || shell.Priority != "warning" || shell.RunsAs != "bash-user" || !shell.FirstSeen.Equal(t0) || !shell.LastSeen.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("findings %+v: want the shell on Deployment web (3 events, warning, runs as bash-user) and the read on Pod bare", got)
	}
	var procs []string
	for _, e := range shell.Last {
		procs = append(procs, e.ProcName)
	}
	if !reflect.DeepEqual(procs, []string{"bash", "sh", "zsh"}) {
		t.Errorf("last events %v, want the newest first", procs)
	}
	if bare := got["Pod/bare Read sensitive file untrusted"]; bare.Subject != (compliance.SubjectKey{Cluster: "c", Namespace: "ns", Kind: "Pod", Name: "bare"}) || bare.Events != 1 || !bare.Unattributed || shell.Unattributed {
		t.Errorf("a Pod the cache does not hold is unattributed, its namespace and cluster kept: %+v; the Pod it holds is attributed: %+v", bare, shell)
	}
	// The metrics event and the detection outside a Pod make no finding, and every event moves the newest time.
	if want := t0.Add(7 * time.Minute); !rt.LastEvent().Equal(want) {
		t.Errorf("last event %s, want %s", rt.LastEvent(), want)
	}
	if n := strings.Count(strings.Join(seen, "\n"), "c workload c/ns/"); n != 3 {
		t.Errorf("%d changes named a workload, want one per detection in a Pod whose finding is listed (3: not the first notice, below warning):\n%s", n, strings.Join(seen, "\n"))
	}
}

func TestRuntimeKeepsTheNewestTenEvents(t *testing.T) {
	rt := NewRuntime(func() string { return "c" }, heldResolver(), nil)
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 15; i++ {
		ev, _ := DecodeRuntimeEvent([]byte(event("r", "Warning", "ns", "web-1-a", fmt.Sprintf("p%02d", i), t0.Add(time.Duration(i)*time.Second))))
		rt.Add(ev)
	}
	f := rt.Findings()[0]
	if f.Events != 15 || len(f.Last) != compliance.RuntimeLastEvents || f.Last[0].ProcName != "p14" || f.Last[9].ProcName != "p05" {
		t.Fatalf("finding %d events, last %+v: want 15 events and the newest ten, p14 to p05", f.Events, f.Last)
	}
}

func TestRuntimeDropsAFindingOlderThanTheReplay(t *testing.T) {
	rt := NewRuntime(func() string { return "c" }, heldResolver(), nil)
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, body := range []string{
		event("old", "Warning", "ns", "a", "p", t0),
		event("new", "Warning", "ns", "b", "p", t0.Add(RuntimeReplay+time.Hour)),
	} {
		ev, _ := DecodeRuntimeEvent([]byte(body))
		rt.Add(ev)
	}
	if fs := rt.Findings(); len(fs) != 1 || fs[0].Rule != "new" {
		t.Fatalf("findings %+v, want only the finding of rule new", fs)
	}
}

// heldResolver is resolver() whose cache holds the namespace ns as well.
func heldResolver() *compliance.CacheResolver {
	r := resolver()
	r.Observe(k8scache.Event{Cluster: "c", Kind: "namespace", Type: k8scache.EventAdded,
		Object: &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "ns"}}}})
	return r
}

// rules is the runtime block of the policy chart's model.
func rules(string) *compliance.RuntimeRules {
	return &compliance.RuntimeRules{MinPriority: "warning", OpenDays: 7}
}

// read takes the bodies as a reading of the stream whose last message is the newest of the subject.
func read(rt *Runtime, bodies ...string) {
	var last uint64
	for range bodies {
		last++
	}
	rt.begin(last)
	var seq uint64
	for _, b := range bodies {
		seq++
		rt.take([]byte(b), seq, nil)
	}
}

func TestRuntimeKeepsTheLastReadingUntilTheNextIsComplete(t *testing.T) {
	var seen changes
	all := 0
	rt := NewRuntime(func() string { return "c" }, heldResolver(), func(ch RuntimeChange) {
		seen.add(ch)
		all += one(ch.All)
	})
	if rt.Unknown() != RuntimeNotRead || rt.Findings() != nil {
		t.Fatalf("before any reading: unknown %q, findings %v; want not known and no list", rt.Unknown(), rt.Findings())
	}
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	shell := event("Terminal shell in container", "Warning", "ns", "web-1-a", "sh", t0)
	read(rt, shell)
	rules := func() []string {
		var out []string
		for _, f := range rt.Findings() {
			out = append(out, f.Rule)
		}
		return out
	}
	if rt.Unknown() != "" || !reflect.DeepEqual(rules(), []string{"Terminal shell in container"}) || all != 1 {
		t.Fatalf("a complete reading: unknown %q, findings %v, %d changes of all; want known, the shell, one change", rt.Unknown(), rules(), all)
	}
	rt.lost(errors.New("nats: connection closed"))
	if rt.Unknown() != "the runtime detections are not read: nats: connection closed" || !reflect.DeepEqual(rules(), []string{"Terminal shell in container"}) || all != 2 {
		t.Fatalf("a lost reading: unknown %q, findings %v, %d changes of all; want not known with the error, the shell kept, a change", rt.Unknown(), rules(), all)
	}
	rt.begin(2)
	rt.take([]byte(event("Read sensitive file untrusted", "Warning", "ns", "web-1-a", "cat", t0.Add(time.Hour))), 1, nil)
	if rt.Unknown() != RuntimeReplaying || !reflect.DeepEqual(rules(), []string{"Terminal shell in container"}) || len(seen) != 0 || all != 2 {
		t.Fatalf("a reading in progress: unknown %q, findings %v, changes %v; want not known, the shell kept, no change", rt.Unknown(), rules(), seen)
	}
	rt.take([]byte(metrics), 2, nil)
	if rt.Unknown() != "" || !reflect.DeepEqual(rules(), []string{"Read sensitive file untrusted"}) || all != 3 {
		t.Fatalf("the reading complete: unknown %q, findings %v; want known and the reading's own finding only", rt.Unknown(), rules())
	}
}

// scopesOf are the scopes of the subjects.
func scopesOf(subjects []compliance.Subject) []compliance.ScopeRef {
	var out []compliance.ScopeRef
	for _, s := range subjects {
		out = append(out, compliance.ScopesOf(s)...)
	}
	return out
}

func TestRuntimeReadsOnceTheCacheHasSyncedAndResetsItsWait(t *testing.T) {
	now, synced := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), false
	var waits []time.Duration
	reads := 0
	rt := NewRuntime(func() string { return "c" }, heldResolver(), nil)
	rt.Now = func() time.Time { return now }
	rt.Synced = func() bool { return synced }
	rt.sleep = func(_ context.Context, d time.Duration) bool {
		if !synced && rt.Unknown() != RuntimeNotSynced {
			t.Errorf("while the cache has not synced: unknown %q", rt.Unknown())
		}
		waits = append(waits, d)
		synced = synced || len(waits) == 3
		now = now.Add(d)
		return len(waits) < 12
	}
	rt.read = func(context.Context, string, compliance.WarnFunc) error {
		if !synced {
			t.Error("the stream was read before the cache synced")
		}
		if reads++; reads == 4 {
			now = now.Add(2 * time.Minute) // a long read
		}
		return errors.New("nats: connection closed")
	}
	rt.Run(context.Background(), "nats://bus", nil)
	s := time.Second
	if want := []time.Duration{s, s, s, s, 2 * s, 4 * s, s, 2 * s, 4 * s, 8 * s, 16 * s, 32 * s}; !reflect.DeepEqual(waits, want) {
		t.Fatalf("waits %v, want three waits for the cache, then doubling, and one second again after the read of two minutes: %v", waits, want)
	}
}

// fixedNow is a resolver with a fixed clock.
type fixedNow struct {
	*compliance.CacheResolver
	now time.Time
}

func (f fixedNow) Now() time.Time { return f.now }

// passing is an adapter of kind testreport whose one finding passes a check on the subject.
type passing struct{ subject compliance.SubjectKey }

func (passing) Kinds() []string { return []string{"testreport"} }
func (p passing) Apply(k8scache.Event, compliance.Resolver) []compliance.Finding {
	return []compliance.Finding{{Check: "probes-present", Source: compliance.SourceKyverno, Subject: p.subject, Result: compliance.Pass}}
}

// The defect of a restart: the replay of an event of a Pod the cache no longer
// holds, here replaced by a rollout, was keyed on the bare Pod, and the
// Deployment, its workload, read clean while the finding was open.
func TestRuntimeAReplayedEventOfADeletedPodNeverReadsClean(t *testing.T) {
	cache, t0 := webCache(t), time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	answer := func() string {
		rt := NewRuntime(func() string { return "c" }, compliance.NewCacheResolver(cache), nil)
		read(rt, event("Read sensitive file untrusted", "Warning", "ns", "web-1-a", "cat", t0), metrics)
		return runtimeAnswerOf(t, cache, rt, t0.Add(time.Hour))
	}
	if got := answer(); got != "0" {
		t.Fatalf("the event of a Pod of web: runtime %q, want 0 (web has an open finding)", got)
	}
	cache["pod"] = nil // a rollout replaced the Pod, then catalyst-api restarted and read the stream again
	if got := answer(); got != compliance.ReasonRuntimeUnattributed {
		t.Fatalf("the replayed event of the deleted Pod: runtime %q, want no number with %q, never clean", got, compliance.ReasonRuntimeUnattributed)
	}
}

func TestRuntimeTimeAloneSendsAChange(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	now := t0
	type timer struct {
		at   time.Time
		fire func()
	}
	var timers []timer
	var seen []string
	rt := NewRuntime(func() string { return "c" }, heldResolver(), func(ch RuntimeChange) {
		var names []string
		for _, s := range ch.Subjects {
			names = append(names, s.Key.Kind+"/"+s.Key.Name)
		}
		sort.Strings(names)
		seen = append(seen, fmt.Sprintf("all=%t %v %v", ch.All, names, ch.Namespaces))
	})
	rt.Now, rt.Rules = func() time.Time { return now }, rules
	rt.After = func(d time.Duration, f func()) func() bool {
		timers = append(timers, timer{now.Add(d), f})
		return func() bool { return true }
	}
	fire := func(at time.Time, want ...string) {
		t.Helper()
		if len(timers) == 0 || !timers[len(timers)-1].at.Equal(at) {
			t.Fatalf("the timer is set to %v, want %s", timers, at)
		}
		seen, now = nil, at
		timers[len(timers)-1].fire()
		if !reflect.DeepEqual(seen, want) {
			t.Fatalf("at %s the changes %v, want %v", at, seen, want)
		}
	}
	read(rt, event("Terminal shell in container", "Warning", "ns", "web-1-a", "sh", t0), event("Contact K8S API server", "Notice", "ns", "web-1-a", "curl", t0), event("Read sensitive file untrusted", "Warning", "ns", "gone-1", "cat", t0))
	fire(t0.Add(24*time.Hour), "all=true [] []")                            // the sensor stops reporting
	fire(t0.AddDate(0, 0, 7), "all=false [Deployment/web Pod/gone-1] [ns]") // the shell and the unattributed read leave open, the latter with its namespace; the notice, below warning, has no deadline
	if n := len(timers); n != 2 {
		t.Fatalf("%d timers set, want none after the last deadline", n)
	}
	seen = nil
	rt.handle([]byte(strings.Replace(metrics, "2026-11-13T05:00:00.000001Z", now.Format(time.RFC3339Nano), 1)), nil)
	if !reflect.DeepEqual(seen, []string{"all=true [] []"}) {
		t.Fatalf("an event after the silence: changes %v, want one of all", seen)
	}
}

func TestRuntimeANamespaceThatNoLongerExistsHasNoFinding(t *testing.T) {
	var seen changes
	rt := NewRuntime(func() string { return "c" }, heldResolver(), func(ch RuntimeChange) { seen.add(ch) })
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	read(rt, event("Read sensitive file untrusted", "Warning", "gone", "x-1", "cat", t0), event("Terminal shell in container", "Warning", "ns", "web-1-a", "sh", t0))
	if fs := rt.Findings(); len(fs) != 1 || fs[0].Subject.Namespace != "ns" {
		t.Fatalf("findings %+v: want the shell of ns only, none of the namespace the cache does not hold", fs)
	}
	seen = nil
	rt.ForgetNamespace("c", "ns")
	if len(rt.Findings()) != 0 || !strings.Contains(strings.Join(seen, "\n"), "c workload c/ns/Deployment/web") {
		t.Fatalf("the namespace deleted: findings %+v, changes %v; want none, and a change of its workload", rt.Findings(), seen)
	}
}

// natsServerModule: the server built by `go install` as internal/natspub does (the nats chart's appVersion).
const natsServerModule = "github.com/nats-io/nats-server/v2@v2.10.16"

// until fails the test when ok does not hold within d.
func until(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s", what, d)
		}
	}
}

// Against a real server: the client reconnects by itself and the ordered consumer hides the
// drop, so the callbacks make the answer not known within 5 s of the disconnect, with a change
// of all, and known again, with one, only once the reading after the reconnect is complete:
// the first known answer holds the event that reached the stream during the outage.
func TestRuntimeIsNotKnownFromADisconnectUntilTheReplayAfterTheReconnect(t *testing.T) {
	dir, store := t.TempDir(), t.TempDir()
	install := exec.Command("go", "install", natsServerModule)
	install.Dir, install.Env = dir, append(os.Environ(), "GOBIN="+dir, "GOFLAGS=", "GOWORK=off")
	if out, err := install.CombinedOutput(); err != nil {
		t.Fatalf("go install %s: %v\n%s", natsServerModule, err, out)
	}
	var ports [2]int
	for i := range ports {
		l, _ := net.Listen("tcp", "127.0.0.1:0") // a free port
		ports[i] = l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
	}
	serve := func(port int, body string) func() { // the server on port with the store; publishes body when given
		bin := filepath.Join(dir, "nats-server")
		cmd := &exec.Cmd{Path: bin, Args: []string{bin, "-js", "-a", "127.0.0.1", "-p", fmt.Sprint(port), "-sd", store}}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stop := sync.OnceFunc(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		t.Cleanup(stop)
		nc, err := (*nats.Conn)(nil), error(nil)
		until(t, 20*time.Second, "the server accepts a connection", func() bool { nc, err = nats.Connect(fmt.Sprintf("nats://127.0.0.1:%d", port)); return err == nil })
		defer nc.Close()
		if js, err := jetstream.New(nc); err == nil && body != "" {
			_, err = js.CreateOrUpdateStream(context.Background(), jetstream.StreamConfig{Name: natsbus.StreamCatalystOrg, Subjects: []string{"catalyst.>"}, Storage: jetstream.FileStorage})
			if _, perr := js.Publish(context.Background(), RuntimeSubject, []byte(body)); err != nil || perr != nil {
				t.Fatal(err, perr)
			}
		}
		return stop
	}
	stop := serve(ports[0], event("Read sensitive file untrusted", "Warning", "ns", "web-1-a", "cat", time.Now()))
	frames := make(chan string, 8) // the answer at each change of all
	var attempts atomic.Int32      // of Run: the reconnect, not a wait of Run, starts the second
	rt := NewRuntime(func() string { return "c" }, heldResolver(), nil)
	answer := func() string { // the reason first: a reading completes with its findings
		state, events := cmp.Or(rt.Unknown(), "known"), 0
		for _, f := range rt.Findings() {
			events += f.Events
		}
		if strings.HasPrefix(state, runtimeDown) {
			state = "down"
		}
		return fmt.Sprint(state, " ", events)
	}
	rt.changed = func(ch RuntimeChange) {
		if ch.All {
			frames <- answer()
		}
	}
	rt.read = func(ctx context.Context, url string, warn compliance.WarnFunc) error {
		attempts.Add(1)
		return rt.consume(ctx, url, warn)
	}
	run, end := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rt.Run(run, fmt.Sprintf("nats://127.0.0.1:%d", ports[0]), nil); close(done) }()
	defer func() { end(); <-done }()
	// The waits are on the changes, not on the answer: Run sends a change after it has set the
	// answer, and a step taken between the two would alter or miss that change.
	var got []string
	change := func() bool { // one more change has arrived
		select {
		case frame := <-frames:
			got = append(got, frame)
			return true
		default:
			return false
		}
	}
	until(t, 20*time.Second, "the first reading complete", change)
	stop()
	until(t, 5*time.Second, "not known after the disconnect", change)
	serve(ports[1], event("Terminal shell in container", "Warning", "ns", "web-1-a", "sh", time.Now()))() // the side-car reaches the stream, the API does not
	time.Sleep(1500 * time.Millisecond)                                                                   // longer than the first wait of Run
	serve(ports[0], "")
	until(t, 30*time.Second, "known again after the reconnect", change)
	first := got[len(got)-1]
	// The callbacks of an attempt whose reading ended leave the answer (consume closing its
	// connection); a closed connection makes it not known and ends the attempt.
	for _, ended := range []bool{true, false} {
		attempt, endAttempt := context.WithCancelCause(context.Background())
		reading, endReading := context.WithCancelCause(attempt)
		o := &nats.Options{}
		for _, opt := range rt.watch(reading, endReading, endAttempt) {
			_ = opt(o)
		}
		if ended {
			endAttempt(nil)
			o.DisconnectedErrCB(nil, nil)
		} else {
			o.ClosedCB(nil)
		}
		if want := map[bool]string{true: "known 2", false: "down 2"}[ended]; answer() != want || !ended && !errors.Is(context.Cause(attempt), nats.ErrConnectionClosed) {
			t.Fatalf("ended %t: %q, the attempt ended with %v; want %q", ended, answer(), context.Cause(attempt), want)
		}
	}
	for change() { // the closed connection's change was sent by this goroutine
	}
	if got := strings.Join(got, ", "); first != "known 2" || got != "known 1, down 1, known 2, down 2" || attempts.Load() != 2 {
		t.Fatalf("known again as %q after %d attempts, changes of all %q: want known, not known since the disconnect with the last reading kept, known again at the reconnect only with the event of the outage", first, attempts.Load(), got)
	}
}

// A detection that changes no answer sends no change (no runtime block, below minPriority,
// closed); one listed after it changed its row; an unattributed one names its namespace.
func TestRuntimeADetectionThatChangesNoAnswerSendsNoChange(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	var seen []string
	rt := NewRuntime(func() string { return "c" }, heldResolver(), func(ch RuntimeChange) { seen = append(seen, fmt.Sprint(ch.All, len(ch.Subjects), ch.Namespaces)) })
	read(rt)
	for i, c := range []struct{ rule, prio, pod, at, want string }{ // at: after t0
		{"a", "Warning", "web-1-a", "0s", "true 0 []"},                             // no runtime block: only the sensor's start
		{"b", "Notice", "web-1-a", "0s", ""}, {"b", "Notice", "web-1-a", "0s", ""}, // below warning
		{"b", "Warning", "web-1-a", "0s", "false 1 []"}, {"b", "Notice", "web-1-a", "0s", "false 1 []"}, // listed: its row moves
		{"c", "Warning", "gone-1", "0s", "false 1 [ns]"}, // a Pod the cache does not hold
		{"d", "Critical", "web-1-a", "-192h", ""},        // closed: 8 days old
		{"e", "Warning", "gone-2", "26h", "true 1 []"},   // the sensor reports again after 26 hours
	} {
		at, _ := time.ParseDuration(c.at)
		seen, rt.Rules, rt.Now = nil, rules, func() time.Time { return t0.Add(max(at, 0) + time.Hour) }
		if i == 0 {
			rt.Rules = nil
		}
		if rt.handle([]byte(event(c.rule, c.prio, "ns", c.pod, "p", t0.Add(at))), nil); strings.Join(seen, "; ") != c.want {
			t.Errorf("detection %d (%s %s on %s): changes %q, want %q", i, c.prio, c.rule, c.pod, seen, c.want)
		}
	}
}

// runtimeAnswerOf is the runtime axis of the Deployment web of cache (webCache), whose runtime
// source is rt, at now: its number, or its reason when it has none.
func runtimeAnswerOf(t *testing.T, cache store, rt *Runtime, now time.Time) string {
	t.Helper()
	web := compliance.SubjectKey{Cluster: "c", Namespace: "ns", Kind: "Deployment", Name: "web"}
	rm := compliance.NewReadModel(nil, fixedNow{compliance.NewCacheResolver(cache), now}, passing{web}).ReadModelsFrom(cache).RuntimeFrom(rt)
	rm.Apply(k8scache.Event{Cluster: "c", Kind: "testreport", Object: &unstructured.Unstructured{Object: map[string]any{"kind": "TestReport", "metadata": map[string]any{"namespace": "ns", "name": "r"}}}})
	v, _ := rm.Subject(web)
	for _, a := range v.Posture.Axes {
		if a.ID == "runtime" && a.Value != nil {
			return fmt.Sprint(*a.Value)
		} else if a.ID == "runtime" {
			return a.Reason
		}
	}
	t.Fatal("no runtime axis of the Deployment web")
	return ""
}

// webCache is the cluster c that runtimeAnswerOf reads.
func webCache(t *testing.T) store {
	b, err := os.ReadFile("../testdata/model-sample.yaml")
	model := &unstructured.Unstructured{}
	if err = errors.Join(err, yaml.Unmarshal(b, &model.Object)); err != nil {
		t.Fatal(err)
	}
	u := func(kind, ns, name string, owner ...any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"kind": kind, "metadata": map[string]any{"namespace": ns, "name": name, "ownerReferences": owner}}}
	}
	return store{"compliancemodel": {model}, "namespace": {u("Namespace", "", "ns")},
		"replicaset": {u("ReplicaSet", "ns", "web-1", map[string]any{"kind": "Deployment", "name": "web", "controller": true})},
		"pod":        {u("Pod", "ns", "web-1-a", map[string]any{"kind": "ReplicaSet", "name": "web-1", "controller": true})}}
}

// The runtime answer of every combination of its four inputs through the read model, the
// table of the ticket: the connection (reconnecting: the reading after the reconnect is the
// row's), the reading, the cluster cache and the sensor. The open finding of web makes 0.
func TestRuntimeAnswerOfEveryCombination(t *testing.T) {
	t0, cache, cells := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), webCache(t), 0
	for row, answers := range map[string]string{ // synced, then not synced; each: reporting, silent, never seen
		"connected complete":        "0 silent silent cache cache cache",
		"connected not complete":    "reading reading reading reading reading reading",
		"disconnected complete":     "down down down down down down",
		"disconnected not complete": "down down down down down down",
		"reconnecting complete":     "0 silent silent cache cache cache",
		"reconnecting not complete": "reading reading reading reading reading reading",
	} {
		for col, want := range strings.Fields(answers) {
			synced, now, bodies := col < 3, t0.Add(time.Hour), []string{event("Read sensitive file untrusted", "Warning", "ns", "web-1-a", "cat", t0)}
			switch col % 3 {
			case 1: // silent
				now = t0.Add(25 * time.Hour)
			case 2: // never seen
				bodies = nil
			}
			rt := NewRuntime(func() string { return "c" }, compliance.NewCacheResolver(cache), nil)
			rt.Now, rt.Synced = func() time.Time { return now }, func() bool { return synced }
			partial := func() { // a reading of the bodies that the message of sequence 9 completes
				rt.begin(9)
				for _, b := range bodies {
					rt.take([]byte(b), 1, nil)
				}
			}
			switch row {
			case "connected complete":
				read(rt, bodies...)
			case "connected not complete":
				partial()
			case "disconnected not complete":
				partial()
				rt.disconnected()
				rt.take([]byte(metrics), 9, nil) // the message that completes it, after the drop
			default: // a complete reading, the drop, the attempt ended while down, then the reading after the reconnect
				read(rt, bodies...)
				rt.disconnected()
				rt.Now = func() time.Time { return now.Add(time.Minute) }
				rt.disconnected() // a later connect fails: still since the first drop
				rt.lost(errors.New("nats: connection closed"))
				switch row {
				case "reconnecting complete":
					read(rt, bodies...)
				case "reconnecting not complete":
					partial()
				}
			}
			want = map[string]string{"0": "0", "silent": compliance.ReasonRuntimeSilent,
				"cache":   compliance.ReasonRuntimeNotKnown + ": " + RuntimeNotSynced,
				"reading": compliance.ReasonRuntimeNotKnown + ": " + RuntimeReplaying,
				"down":    compliance.ReasonRuntimeNotKnown + ": " + runtimeDown + now.Format(time.RFC3339)}[want]
			if got := runtimeAnswerOf(t, cache, rt, now); got != want {
				t.Errorf("%s, cache synced %t, sensor column %d: %q, want %q", row, synced, col%3, got, want)
			}
			cells++
		}
	}
	if cells != 36 {
		t.Fatalf("%d cells, want 3 connections x 2 readings x 2 caches x 3 sensors", cells)
	}
}
