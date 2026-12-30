package adapters

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
)

// The runtime detections of rule R (CMP-101). The runtime sensor's side-car
// publishes every event of the sensor, as the sensor's own JSON (schema:
// runtime_event.schema.json beside this file), on RuntimeSubject of the
// JetStream stream CATALYST_ORG, which the chart of bp-nats-jetstream
// declares, so the stream exists before the side-car publishes. The
// publish is plain NATS with no acknowledgement: an event published while
// NATS is unreachable is lost, and the sensor's own log still holds it.
//
// Runtime reads the subject with an ordered consumer that starts RuntimeReplay
// before now on every start and has no durable name, so its read model is
// rebuilt from the stream; it aggregates the events by rule R and keeps only
// the kept fields of each event. It is the compliance.RuntimeSource of the
// read model. Its answer has three states: the findings; not reporting (no
// event in 24 hours, which the read model judges); and not known, while the
// cluster cache has not synced (the owner of a Pod is not known before it
// has), the consumer is not connected, or its replay has not reached the
// newest event of the subject. A new replay is read beside the last complete
// one, which the read model keeps until the new one is complete.

// RuntimeSubject is the subject the side-car publishes on (contract C3).
const RuntimeSubject = "catalyst.security.runtime_detected.v1"

// RuntimeMetricsRule is the rule of the sensor's periodic metrics event: the
// heartbeat of the sensor, never a finding.
const RuntimeMetricsRule = "Falco internal: metrics snapshot"

// RuntimeReplay is how far back the consumer starts: the largest openDays
// of the model and the stream's own age limit, so a change of openDays needs
// no restart.
const RuntimeReplay = 14 * 24 * time.Hour

// The reasons the findings are not known (Runtime.Unknown).
const (
	RuntimeNotRead   = "the runtime detections have not been read from the stream yet"
	RuntimeNotSynced = "the cluster cache has not synced, so the owner of a Pod is not known yet"
	RuntimeReplaying = "the stream is being read again"
	runtimeLost      = "the runtime detections are not read: "
	runtimeDown      = "the stream is not connected since " // and the instant, RFC 3339
)

// RuntimeEvent is one event of the sensor with its kept fields: rule,
// priority, time, k8s.ns.name, k8s.pod.name, container.name,
// container.image.repository, container.image.tag, user.name, proc.name,
// evt.type, fd.name and tags. Every other field, the formatted output line
// and the command line included, is dropped when the event is decoded.
type RuntimeEvent struct {
	Rule     string
	Priority string // lower case, one of compliance.Priorities
	Time     time.Time

	Namespace, Pod, Container, ImageRepository, ImageTag, User, Proc, EvtType, FdName string

	Tags []string // without the empty tag the side-car adds
}

// keptFields are the output fields an event keeps, each with the field of
// RuntimeEvent it fills.
var keptFields = map[string]func(*RuntimeEvent) *string{
	"k8s.ns.name":                func(e *RuntimeEvent) *string { return &e.Namespace },
	"k8s.pod.name":               func(e *RuntimeEvent) *string { return &e.Pod },
	"container.name":             func(e *RuntimeEvent) *string { return &e.Container },
	"container.image.repository": func(e *RuntimeEvent) *string { return &e.ImageRepository },
	"container.image.tag":        func(e *RuntimeEvent) *string { return &e.ImageTag },
	"user.name":                  func(e *RuntimeEvent) *string { return &e.User },
	"proc.name":                  func(e *RuntimeEvent) *string { return &e.Proc },
	"evt.type":                   func(e *RuntimeEvent) *string { return &e.EvtType },
	"fd.name":                    func(e *RuntimeEvent) *string { return &e.FdName },
}

// DecodeRuntimeEvent reads one message of the side-car. rule, priority and
// time are required; every output field is optional and may be null. A
// number is kept as its text: a 19-digit integer is never read as float64.
func DecodeRuntimeEvent(body []byte) (RuntimeEvent, error) {
	var raw struct {
		Rule         *string                    `json:"rule"`
		Priority     *string                    `json:"priority"`
		Time         *string                    `json:"time"`
		OutputFields map[string]json.RawMessage `json:"output_fields"`
		Tags         []string                   `json:"tags"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return RuntimeEvent{}, fmt.Errorf("runtime event: %w", err)
	}
	if raw.Rule == nil || *raw.Rule == "" || raw.Priority == nil || raw.Time == nil {
		return RuntimeEvent{}, errors.New("runtime event: rule, priority and time are required")
	}
	if compliance.PriorityRank(*raw.Priority) < 0 {
		return RuntimeEvent{}, fmt.Errorf("runtime event: priority %q is not one of %s", *raw.Priority, strings.Join(compliance.Priorities, ", "))
	}
	at, err := time.Parse(time.RFC3339Nano, *raw.Time)
	if err != nil {
		return RuntimeEvent{}, fmt.Errorf("runtime event: time: %w", err)
	}
	ev := RuntimeEvent{Rule: *raw.Rule, Priority: strings.ToLower(*raw.Priority), Time: at, Tags: []string{}}
	for name, field := range keptFields {
		v, err := fieldText(raw.OutputFields[name])
		if err != nil {
			return RuntimeEvent{}, fmt.Errorf("runtime event: output field %s: %w", name, err)
		}
		*field(&ev) = v
	}
	for _, t := range raw.Tags {
		if t != "" {
			ev.Tags = append(ev.Tags, t)
		}
	}
	return ev, nil
}

// fieldText is the text of an output field: a string, the literal of a
// number, or "" for null or an absent field.
func fieldText(v json.RawMessage) (string, error) {
	v = bytes.TrimSpace(v)
	switch {
	case len(v) == 0 || string(v) == "null":
		return "", nil
	case v[0] == '"':
		var s string
		err := json.Unmarshal(v, &s)
		return s, err
	}
	var n json.Number
	if err := json.Unmarshal(v, &n); err != nil {
		return "", errors.New("not a string, a number or null")
	}
	return n.String(), nil
}

// RuntimeChange is what changed the runtime answer of a cluster: the
// subjects of the findings an event, a deadline or a deleted namespace
// changed, or All when the answer of every subject changed (the findings
// became known or not known, the sensor started or stopped reporting).
// Namespaces: those of the unattributed findings it changed, whose workloads changed too (none with All).
type RuntimeChange struct {
	Cluster    string
	Subjects   []compliance.Subject
	Namespaces []string
	All        bool
}

// runtimeModel is one reading of the stream: the findings and the time of
// the newest event.
type runtimeModel struct {
	findings map[runtimeKey]*compliance.RuntimeFinding
	last     time.Time
}

type runtimeKey struct {
	subject compliance.SubjectKey
	rule    string
}

// Runtime is the read model of rule R: one finding per cluster, top owner and
// rule, of the cluster Own names, and the time of the newest event. It is
// safe for concurrent use.
type Runtime struct {
	own      func() string
	resolver compliance.Resolver
	changed  func(RuntimeChange)

	// Rules is the runtime block of a cluster's model, whose openDays and
	// minPriority set the deadlines of the timer; nil or a nil block: none.
	Rules func(cluster string) *compliance.RuntimeRules
	// Synced reports whether the cluster cache has synced; nil: it has.
	Synced func() bool
	// Now and After are the clock and the timer: time.Now and
	// time.AfterFunc when nil (the tests set them).
	Now   func() time.Time
	After func(time.Duration, func()) func() bool

	read  func(ctx context.Context, url string, warn compliance.WarnFunc) error // one attempt of Run: consume when nil
	sleep func(ctx context.Context, d time.Duration) bool                       // a wait of Run: false when ctx ended

	mu     sync.RWMutex
	live   *runtimeModel // the last complete reading, which the read model sees; nil until one is complete
	next   *runtimeModel // the reading in progress; nil when none
	target uint64        // the stream sequence whose message completes the reading in progress
	reason string        // why the findings are not known; "" when they are
	down   time.Time     // since when the stream is not connected; zero from the next reading on
	at     time.Time     // the instant the timer is set to; zero when none
	stop   func() bool   // stops the set timer
	since  time.Time     // the end of the last firing: a deadline after it fires next
}

// NewRuntime returns a runtime read model that does not know its findings
// yet. own names the cluster every event is attributed to: the cluster the
// API holds as its own, because only that region's side-car reaches the NATS
// the API reads. resolver gives the top owner of a Pod and the scopes of a
// subject, and, when it is a compliance.CacheResolver, whether the cache
// holds a Pod or a namespace. changed, when not nil, is told every change of
// the answer (a change frame of kind runtime).
func NewRuntime(own func() string, resolver compliance.Resolver, changed func(RuntimeChange)) *Runtime {
	return &Runtime{own: own, resolver: resolver, changed: changed, reason: RuntimeNotRead}
}

// Cluster is the cluster every event is attributed to.
func (rt *Runtime) Cluster() string {
	if rt.own == nil {
		return ""
	}
	return rt.own()
}

func (rt *Runtime) now() time.Time {
	if rt.Now != nil {
		return rt.Now()
	}
	return time.Now()
}

func (rt *Runtime) send(ch RuntimeChange) {
	if ch.All {
		ch.Namespaces = nil // every subject changed
	}
	if rt.changed != nil && (ch.All || len(ch.Subjects)+len(ch.Namespaces) > 0) {
		rt.changed(ch)
	}
}

// holds reports whether the cache holds the object; a resolver that cannot
// tell holds every object.
func (rt *Runtime) holds(cluster, namespace, kind, name string) bool {
	h, ok := rt.resolver.(interface {
		Holds(cluster, namespace, kind, name string) bool
	})
	return !ok || h.Holds(cluster, namespace, kind, name)
}

// Add takes one event. Every event moves the time of the newest event, the
// metrics event too. A detection of a process in a Pod is added to the
// finding of its rule on the Pod's top owner; on the Pod itself, unattributed,
// when the cache does not hold the Pod (it was deleted, or replaced by a
// rollout); and on nothing when the cache does not hold its namespace, whose
// findings are closed (ForgetNamespace). The metrics event and a detection
// outside a Pod make no finding. An event of the reading in progress changes
// nothing the read model sees, so it sends no change; nor does a detection
// whose finding rule R does not list after it (an event never unlists one).
func (rt *Runtime) Add(ev RuntimeEvent) {
	cluster := rt.Cluster()
	rules := rt.rules(cluster)
	finding := ev.Rule != RuntimeMetricsRule && ev.Namespace != "" && ev.Pod != "" && cluster != ""
	var s compliance.Subject
	unattributed := false
	if finding { // outside the lock: the resolver reads the cache
		s.Key = compliance.SubjectKey{Cluster: cluster, Namespace: ev.Namespace, Kind: "Pod", Name: ev.Pod}
		switch {
		case !rt.holds(cluster, "", "Namespace", ev.Namespace):
			finding = false
		case !rt.holds(cluster, ev.Namespace, "Pod", ev.Pod):
			unattributed = true
		case rt.resolver != nil:
			s = rt.resolver.Subject(rt.resolver.TopOwner(cluster, ev.Namespace, "Pod", ev.Pod))
		}
	}
	now := rt.now()
	rt.mu.Lock()
	m, live := rt.next, rt.next == nil
	if live {
		if rt.live == nil {
			rt.live = &runtimeModel{findings: map[runtimeKey]*compliance.RuntimeFinding{}}
		}
		m = rt.live
	}
	silent := now.Sub(m.last) >= compliance.RuntimeSilentAfter
	if ev.Time.After(m.last) {
		m.last = ev.Time
	}
	woke := silent && now.Sub(m.last) < compliance.RuntimeSilentAfter
	changed := false
	if finding {
		k := runtimeKey{subject: s.Key, rule: ev.Rule}
		m.add(ev, k, unattributed)
		changed = rules != nil && compliance.RuntimeState(*m.findings[k], rules, nil, now) != ""
	}
	rt.mu.Unlock()
	if !live {
		return
	}
	ch := RuntimeChange{Cluster: cluster, All: woke}
	if changed {
		ch.Subjects = []compliance.Subject{s}
		if unattributed {
			ch.Namespaces = []string{ev.Namespace}
		}
	}
	rt.send(ch)
	rt.Arm()
}

// add adds a detection to the finding of its rule on the subject.
func (m *runtimeModel) add(ev RuntimeEvent, k runtimeKey, unattributed bool) {
	f := m.findings[k]
	if f == nil {
		m.prune()
		f = &compliance.RuntimeFinding{Subject: k.subject, Rule: ev.Rule, Priority: ev.Priority, FirstSeen: ev.Time, LastSeen: ev.Time, Unattributed: unattributed}
		m.findings[k] = f
	}
	f.Events++
	if compliance.PriorityRank(ev.Priority) < compliance.PriorityRank(f.Priority) {
		f.Priority = ev.Priority
	}
	if ev.Time.Before(f.FirstSeen) {
		f.FirstSeen = ev.Time
	}
	if !ev.Time.Before(f.LastSeen) {
		f.LastSeen, f.RunsAs = ev.Time, ev.User
	}
	row := compliance.RuntimeEventRow{Time: ev.Time.UTC(), ProcName: ev.Proc, EvtType: ev.EvtType, FdName: ev.FdName}
	at := sort.Search(len(f.Last), func(i int) bool { return f.Last[i].Time.Before(row.Time) })
	if at < compliance.RuntimeLastEvents {
		f.Last = append(f.Last[:at], append([]compliance.RuntimeEventRow{row}, f.Last[at:]...)...)
		f.Last = f.Last[:min(len(f.Last), compliance.RuntimeLastEvents)]
	}
}

// prune drops the findings with no event within RuntimeReplay of the newest
// event: no openDays of the model keeps them open.
func (m *runtimeModel) prune() {
	for k, f := range m.findings {
		if m.last.Sub(f.LastSeen) > RuntimeReplay {
			delete(m.findings, k)
		}
	}
}

// Findings returns a copy of every finding of the last complete reading, in
// no order; nil while no reading is complete.
func (rt *Runtime) Findings() []compliance.RuntimeFinding {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.live == nil {
		return nil
	}
	out := make([]compliance.RuntimeFinding, 0, len(rt.live.findings))
	for _, f := range rt.live.findings {
		c := *f
		c.Last = append([]compliance.RuntimeEventRow{}, f.Last...)
		out = append(out, c)
	}
	return out
}

// LastEvent is the time of the newest event of the last complete reading;
// zero when none arrived.
func (rt *Runtime) LastEvent() time.Time {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.live == nil {
		return time.Time{}
	}
	return rt.live.last
}

// Unknown is why the findings are not known now; "" when they are, and not
// while the cluster cache has not synced.
func (rt *Runtime) Unknown() string {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.reason == "" && rt.Synced != nil && !rt.Synced() {
		return RuntimeNotSynced
	}
	return rt.reason
}

// ForgetNamespace closes the findings of a namespace the cluster deleted.
func (rt *Runtime) ForgetNamespace(cluster, namespace string) {
	ch := RuntimeChange{Cluster: cluster}
	rt.mu.Lock()
	for _, m := range []*runtimeModel{rt.live, rt.next} {
		if m == nil {
			continue
		}
		for k, f := range m.findings {
			if k.subject.Cluster == cluster && k.subject.Namespace == namespace {
				delete(m.findings, k)
				if m == rt.live {
					ch.Subjects = append(ch.Subjects, compliance.Subject{Key: f.Subject})
				}
			}
		}
	}
	rt.mu.Unlock()
	rt.send(ch)
}

// begin starts a reading of the stream beside the last complete one. target
// is the stream sequence of the newest message of the subject the reading
// must reach; 0: the subject has none, and the reading is complete at once.
func (rt *Runtime) begin(target uint64) {
	rt.mu.Lock()
	rt.next, rt.target = &runtimeModel{findings: map[runtimeKey]*compliance.RuntimeFinding{}}, target
	rt.reason, rt.down = RuntimeReplaying, time.Time{}
	rt.mu.Unlock()
	if target == 0 {
		rt.complete()
	}
}

// take takes the message of stream sequence seq of the reading, and
// completes the reading when the message is its target.
func (rt *Runtime) take(body []byte, seq uint64, warn compliance.WarnFunc) {
	rt.handle(body, warn)
	rt.mu.RLock()
	done := rt.next != nil && seq >= rt.target
	rt.mu.RUnlock()
	if done {
		rt.complete()
	}
}

// complete makes the reading in progress the one the read model sees: the
// findings are known. A reading the connection dropped under never completes.
func (rt *Runtime) complete() {
	rt.mu.Lock()
	if rt.next == nil || !rt.down.IsZero() {
		rt.mu.Unlock()
		return
	}
	rt.live, rt.next, rt.target, rt.reason = rt.next, nil, 0, ""
	rt.mu.Unlock()
	rt.send(RuntimeChange{Cluster: rt.Cluster(), All: true})
	rt.Arm()
}

// lost ends the reading in progress: the findings are not known, and the
// last complete reading stays; a lost connection stays the reason.
func (rt *Runtime) lost(err error) {
	rt.mu.Lock()
	known := rt.reason == ""
	rt.next, rt.target = nil, 0
	if rt.down.IsZero() {
		rt.reason = runtimeLost + fmt.Sprint(err)
	}
	rt.mu.Unlock()
	if known {
		rt.send(RuntimeChange{Cluster: rt.Cluster(), All: true})
	}
}

// disconnected: the stream is not connected (a disconnect, a closed or no
// connection); the findings are not known until a next reading is complete.
func (rt *Runtime) disconnected() {
	rt.mu.Lock()
	known := rt.reason == ""
	rt.down = cmp.Or(rt.down, rt.now()) // since the first drop
	rt.reason = runtimeDown + rt.down.UTC().Format(time.RFC3339)
	rt.mu.Unlock()
	if known {
		rt.send(RuntimeChange{Cluster: rt.Cluster(), All: true})
	}
}

// The one timer of rule R. Time alone changes the answer twice: the sensor
// stops reporting 24 hours after its newest event, and a finding at or above
// minPriority leaves open openDays after its newest event. The timer is set
// to the nearest such instant of the last complete reading; when it fires,
// the change of everything that changed since the last firing is sent and
// the timer is set again. Nothing polls and no request computes it: Arm runs
// when a reading completes, after every event of the read model and after
// a change of the model (openDays).

// deadlines calls fn with each instant at which time alone changes the
// answer of the last complete reading: f is nil for the instant the sensor
// stops reporting. rt.mu is held.
func (rt *Runtime) deadlines(rules *compliance.RuntimeRules, fn func(at time.Time, f *compliance.RuntimeFinding)) {
	m := rt.live
	if m == nil {
		return
	}
	if !m.last.IsZero() {
		fn(m.last.Add(compliance.RuntimeSilentAfter), nil)
	}
	if rules == nil {
		return
	}
	for _, f := range m.findings {
		if r := compliance.PriorityRank(f.Priority); r >= 0 && r <= compliance.PriorityRank(rules.MinPriority) {
			fn(f.LastSeen.AddDate(0, 0, rules.OpenDays), f)
		}
	}
}

func (rt *Runtime) rules(cluster string) *compliance.RuntimeRules {
	if rt.Rules == nil {
		return nil
	}
	return rt.Rules(cluster)
}

// Arm sets the timer to the nearest deadline after now, when that is earlier
// than the instant it is set to or when it is set to none.
func (rt *Runtime) Arm() {
	now, rules := rt.now(), rt.rules(rt.Cluster())
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.since.IsZero() {
		rt.since = now
	}
	var next time.Time
	rt.deadlines(rules, func(at time.Time, _ *compliance.RuntimeFinding) {
		if at.After(now) && (next.IsZero() || at.Before(next)) {
			next = at
		}
	})
	if next.IsZero() || (!rt.at.IsZero() && !next.Before(rt.at)) {
		return
	}
	if rt.stop != nil {
		rt.stop()
	}
	after := rt.After
	if after == nil {
		after = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	rt.at, rt.stop = next, after(next.Sub(now), rt.fire)
}

// fire sends the change of every deadline passed since the last firing, then
// sets the timer again.
func (rt *Runtime) fire() {
	cluster := rt.Cluster()
	now, rules := rt.now(), rt.rules(cluster)
	ch := RuntimeChange{Cluster: cluster}
	var closed []compliance.RuntimeFinding
	rt.mu.Lock()
	since := rt.since
	rt.at, rt.stop, rt.since = time.Time{}, nil, now
	rt.deadlines(rules, func(at time.Time, f *compliance.RuntimeFinding) {
		if at.After(since) && !at.After(now) {
			if f == nil {
				ch.All = true
			} else {
				closed = append(closed, *f)
			}
		}
	})
	rt.mu.Unlock()
	for _, f := range closed {
		s := compliance.Subject{Key: f.Subject}
		switch {
		case f.Unattributed:
			ch.Namespaces = append(ch.Namespaces, f.Subject.Namespace)
		case rt.resolver != nil:
			s = rt.resolver.Subject(f.Subject)
		}
		ch.Subjects = append(ch.Subjects, s)
	}
	rt.send(ch)
	rt.Arm()
}

// handle takes one message of the subject. A message that does not decode
// is logged and dropped.
func (rt *Runtime) handle(body []byte, warn compliance.WarnFunc) {
	ev, err := DecodeRuntimeEvent(body)
	if err != nil {
		if warn != nil {
			warn("compliance: a runtime event was dropped", "subject", RuntimeSubject, "err", err)
		}
		return
	}
	rt.Add(ev)
}

// runtimeBackoff bounds the wait between two attempts to read the stream; an
// attempt that read for at least as long resets the wait.
const runtimeBackoff = time.Minute

// Run reads RuntimeSubject from the NATS at url until ctx ends. It starts an
// attempt only when the cluster cache has synced. An attempt that ends is
// logged and made again after a wait that doubles up to runtimeBackoff, and
// starts again at one second after an attempt that read for runtimeBackoff
// or longer. While no attempt reads, the findings are not known and the
// last complete reading is kept.
func (rt *Runtime) Run(ctx context.Context, url string, warn compliance.WarnFunc) {
	read, sleep := rt.read, rt.sleep
	if read == nil {
		read = rt.consume
	}
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) bool {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-t.C:
				return true
			}
		}
	}
	for wait := time.Second; ctx.Err() == nil; {
		for rt.Synced != nil && !rt.Synced() {
			rt.mu.Lock()
			if rt.reason != "" {
				rt.reason = RuntimeNotSynced
			}
			rt.mu.Unlock()
			if !sleep(ctx, time.Second) {
				return
			}
		}
		began := rt.now()
		err := read(ctx, url, warn)
		if ctx.Err() != nil {
			return
		}
		rt.lost(err)
		if rt.now().Sub(began) >= runtimeBackoff {
			wait = time.Second
		}
		if warn != nil {
			warn("compliance: the runtime events are not read; reading again", "subject", RuntimeSubject, "err", err, "wait", wait.String())
		}
		if !sleep(ctx, wait) {
			return
		}
		wait = min(2*wait, runtimeBackoff)
	}
}

// errDown, then errReconnected end an attempt of Run (watch): a disconnect, the reconnect.
var errDown, errReconnected = errors.New("the connection to NATS was lost"), errors.New("the connection to NATS is back")

// consume is one attempt of Run: an ordered consumer of the subject from
// RuntimeReplay before now, read until ctx ends or the consumer fails. The
// reading is complete when it reaches the newest message of the subject. The
// ordered consumer hides a lost connection (Next waits, and resets on the
// reconnect): the client's callbacks (watch) end the reading at the
// disconnect, and the attempt at the reconnect.
func (rt *Runtime) consume(ctx context.Context, url string, warn compliance.WarnFunc) (err error) {
	attempt, endAttempt := context.WithCancelCause(ctx)
	reading, endReading := context.WithCancelCause(attempt)
	nc, err := nats.Connect(url, append(rt.watch(reading, endReading, endAttempt), nats.Name("catalyst-api/runtime-detections"), nats.Timeout(10*time.Second), nats.MaxReconnects(-1))...)
	if err != nil {
		endAttempt(nil)
		rt.disconnected()
		return fmt.Errorf("connect: %w", err)
	}
	defer nc.Close()
	defer func() {
		if errors.Is(context.Cause(reading), errDown) { // the attempt ends at the reconnect
			<-attempt.Done()
			err = context.Cause(attempt)
		}
		endAttempt(nil) // before the close: the callbacks of this attempt act no more
	}()
	js, err := jetstream.New(nc)
	if err != nil {
		return fmt.Errorf("jetstream: %w", err)
	}
	start := rt.now().Add(-RuntimeReplay)
	stream, err := js.Stream(reading, natsbus.StreamCatalystOrg)
	if err != nil {
		return fmt.Errorf("stream %s: %w", natsbus.StreamCatalystOrg, err)
	}
	var target uint64
	switch newest, err := stream.GetLastMsgForSubject(reading, RuntimeSubject); {
	case err == nil && !newest.Time.Before(start):
		target = newest.Sequence
	case err != nil && !errors.Is(err, jetstream.ErrMsgNotFound):
		return fmt.Errorf("the newest message of %s: %w", RuntimeSubject, err)
	}
	cons, err := js.OrderedConsumer(reading, natsbus.StreamCatalystOrg, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{RuntimeSubject},
		DeliverPolicy:  jetstream.DeliverByStartTimePolicy,
		OptStartTime:   &start,
	})
	if err != nil {
		return fmt.Errorf("consumer of stream %s: %w", natsbus.StreamCatalystOrg, err)
	}
	msgs, err := cons.Messages()
	if err != nil {
		return fmt.Errorf("messages: %w", err)
	}
	stop := context.AfterFunc(reading, msgs.Stop)
	defer stop()
	defer msgs.Stop()
	rt.begin(target)
	for {
		msg, err := msgs.Next()
		if cause := context.Cause(reading); cause != nil {
			return cause
		}
		if err != nil {
			return fmt.Errorf("next: %w", err)
		}
		var seq uint64
		if md, err := msg.Metadata(); err == nil {
			seq = md.Sequence.Stream
		}
		rt.take(msg.Data(), seq, warn)
	}
}

// watch is the callbacks DisconnectErrHandler, ReconnectHandler and ClosedHandler of nats.go
// for an attempt (consume); once its reading has ended they leave the findings as they are.
func (rt *Runtime) watch(reading context.Context, endReading, endAttempt context.CancelCauseFunc) []nats.Option {
	down := func(end context.CancelCauseFunc, cause error) {
		if reading.Err() == nil {
			rt.disconnected()
		}
		end(cause)
	}
	return []nats.Option{
		nats.DisconnectErrHandler(func(*nats.Conn, error) { down(endReading, errDown) }),
		nats.ReconnectHandler(func(*nats.Conn) { endAttempt(errReconnected) }),
		nats.ClosedHandler(func(*nats.Conn) { down(endAttempt, nats.ErrConnectionClosed) }),
	}
}
