package adapters

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
)

// The break-glass uses of the console (CMP-152). A write of the resource
// browser that Git does not own needs break-glass (clusterwrite.BreakGlass):
// before the write the API publishes its intent, an audit event of type
// break-glass and phase intent whose sovereignId is the cluster written to,
// on BreakGlassSubject of the JetStream stream CATALYST_ORG, and it refuses
// the write when the stream does not acknowledge the intent. So the stream
// holds every use made through the console, for as long as it keeps its
// messages. After the write the API publishes the result, the same use: it
// is not counted, and a result without its intent counts nothing.
//
// BreakGlass reads the subject with an ordered consumer from the first
// message of the stream on every start and on every reconnect, with no
// durable name: its count is kept in memory only, as the id of each intent
// with the cluster it names, and rebuilt from the stream. An id counts once,
// however often it is read. A new reading is made beside the last complete
// one, which stays until the new one is complete; the count is from the
// first message the stream holds. It is the compliance.BreakGlassSource of
// route R18. The count is not known while no reading is complete, while the
// stream is read again or not connected, while the reading has not reached
// the newest message, and while it holds an audit event it could not read.

// BreakGlassSubject is the subject of the audit events: natspub.AuditSubject,
// which this package cannot import (package natspub imports the handler,
// which imports this package).
const BreakGlassSubject = "catalyst.audit.recorded.v1"

// The reasons the uses are not known (BreakGlass.Unknown), each a sentence route R18 shows as it is.
const (
	BreakGlassNotRead    = "The audit events have not been read from the stream yet"
	BreakGlassReplaying  = "The stream of the audit events is being read again"
	breakGlassLost       = "The audit events are not read: "
	breakGlassDown       = "The stream of the audit events is not connected since " // and the instant, RFC 3339
	breakGlassBehind     = "The reading has not reached the last %d audit events of the stream yet"
	breakGlassUnreadable = "%d audit events could not be read, so a use may be missing; the first: %s"
)

// breakGlassReading is one reading of the stream.
type breakGlassReading struct {
	uses       map[string]string // the id of each break-glass intent → the cluster it names, "" when none
	since      time.Time         // the time of the first message the stream holds
	unreadable int               // the messages of the subject it could not read
	first      string            // the error of the first of them
}

// BreakGlass is the read model of the break-glass uses: the intents of the
// stream by the cluster written to. It is safe for concurrent use.
type BreakGlass struct {
	changed func(clusters []string) // told the clusters whose count changed; nil: every cluster

	// Now is the clock: time.Now when nil (the tests set it).
	Now func() time.Time

	read  func(ctx context.Context, url string, warn compliance.WarnFunc) error // one attempt of Run: consume when nil
	sleep func(ctx context.Context, d time.Duration) bool                       // a wait of Run: false when ctx ended

	mu     sync.RWMutex
	live   *breakGlassReading // the last complete reading; nil until one is complete
	next   *breakGlassReading // the reading in progress; nil when none
	target uint64             // the stream sequence whose message completes the reading in progress
	reason string             // why the uses are not known, besides the reading's own; "" when they are
	behind uint64             // the messages of the subject after the last one the live reading took
	down   time.Time          // since when the stream is not connected; zero from the next reading on
}

// NewBreakGlass returns a read model of the break-glass uses that does not
// know them yet. changed, when not nil, is told every change of the answer:
// the cluster of a new use, or nil when the answer of every cluster changed
// (a reading completed, the uses became known or not known, or a use names
// no cluster).
func NewBreakGlass(changed func(clusters []string)) *BreakGlass {
	return &BreakGlass{changed: changed, reason: BreakGlassNotRead}
}

func (bg *BreakGlass) now() time.Time {
	if bg.Now != nil {
		return bg.Now()
	}
	return time.Now()
}

func (bg *BreakGlass) send(clusters []string) {
	if bg.changed != nil {
		bg.changed(clusters)
	}
}

// Uses returns the uses of the last complete reading by the cluster written
// to ("" for an intent that names no cluster) and the time they are counted
// from; nil while no reading is complete.
func (bg *BreakGlass) Uses() (map[string]int, time.Time) {
	bg.mu.RLock()
	defer bg.mu.RUnlock()
	if bg.live == nil {
		return nil, time.Time{}
	}
	out := map[string]int{}
	for _, cluster := range bg.live.uses {
		out[cluster]++
	}
	return out, bg.live.since
}

// Unknown is why the uses are not known now, a sentence; "" when they are.
func (bg *BreakGlass) Unknown() string {
	bg.mu.RLock()
	defer bg.mu.RUnlock()
	return bg.unknown()
}

// unknown is Unknown; bg.mu is held.
func (bg *BreakGlass) unknown() string {
	switch {
	case bg.reason != "":
		return bg.reason
	case bg.live.unreadable > 0:
		return fmt.Sprintf(breakGlassUnreadable, bg.live.unreadable, bg.live.first)
	case bg.behind > 0:
		return fmt.Sprintf(breakGlassBehind, bg.behind)
	}
	return ""
}

// decodeBreakGlass reads one message of the subject: the id of a break-glass
// intent and the cluster it names (its sovereignId, set to the cluster
// written to); intent is false for any other event, a result included. A
// message that is not an audit event, and a break-glass event with no id or
// a phase other than intent and result, is an error.
func decodeBreakGlass(body []byte) (id, cluster string, intent bool, err error) {
	ce, err := natsbus.DecodeCloudEvent(body)
	if err != nil {
		return "", "", false, err
	}
	var ev audit.Event
	if err := json.Unmarshal(ce.Data, &ev); err != nil {
		return "", "", false, fmt.Errorf("audit event %s: %w", ce.ID, err)
	}
	if ev.AuditType != clusterwrite.AuditTypeBreakGlass || ev.Phase == audit.PhaseResult {
		return "", "", false, nil
	}
	if ev.Phase != audit.PhaseIntent {
		return "", "", false, fmt.Errorf("break-glass event %s: phase %q is neither %s nor %s", cmp.Or(ev.ID, ce.ID), ev.Phase, audit.PhaseIntent, audit.PhaseResult)
	}
	if id = cmp.Or(ev.ID, ce.ID); id == "" {
		return "", "", false, errors.New("break-glass intent: no id")
	}
	return id, strings.TrimSpace(ev.SovereignID), true, nil
}

// begin starts a reading of the stream beside the last complete one: since
// is the time of the first message the stream holds, target the stream
// sequence of the newest message of the subject the reading must reach (0:
// the subject has none, and the reading is complete at once).
func (bg *BreakGlass) begin(target uint64, since time.Time) {
	bg.mu.Lock()
	bg.next, bg.target = &breakGlassReading{uses: map[string]string{}, since: since}, target
	bg.reason, bg.down = BreakGlassReplaying, time.Time{}
	bg.mu.Unlock()
	if target == 0 {
		bg.complete(0)
	}
}

// take takes the message of stream sequence seq, after which the subject
// holds pending messages more. It completes the reading in progress when
// the message is its target; after that, every message is taken into the
// live reading.
func (bg *BreakGlass) take(body []byte, seq, pending uint64, warn compliance.WarnFunc) {
	id, cluster, intent, err := decodeBreakGlass(body)
	if err != nil && warn != nil {
		warn("compliance: an audit event could not be read", "subject", BreakGlassSubject, "seq", seq, "err", err)
	}
	bg.mu.Lock()
	r, live := bg.next, bg.next == nil
	if live {
		r = bg.live
	}
	if r == nil { // no reading began: nothing to take into
		bg.mu.Unlock()
		return
	}
	known := live && bg.unknown() == ""
	added := false
	switch {
	case err != nil:
		if r.unreadable++; r.first == "" {
			r.first = err.Error()
		}
	case intent:
		if _, seen := r.uses[id]; !seen {
			r.uses[id], added = cluster, true
		}
	}
	done := !live && seq >= bg.target
	if live {
		bg.behind = pending
	}
	flipped := live && known != (bg.unknown() == "")
	bg.mu.Unlock()
	switch {
	case done:
		bg.complete(pending)
	case flipped || added && known && cluster == "":
		bg.send(nil)
	case added && known:
		bg.send([]string{cluster})
	}
}

// complete makes the reading in progress the one the answer reads, with
// pending messages of the subject after its last. A reading the connection
// dropped under never completes.
func (bg *BreakGlass) complete(pending uint64) {
	bg.mu.Lock()
	if bg.next == nil || !bg.down.IsZero() {
		bg.mu.Unlock()
		return
	}
	bg.live, bg.next, bg.target, bg.reason, bg.behind = bg.next, nil, 0, "", pending
	bg.mu.Unlock()
	bg.send(nil)
}

// lost ends the reading in progress: the uses are not known, and the last
// complete reading stays; a lost connection stays the reason.
func (bg *BreakGlass) lost(err error) {
	bg.mu.Lock()
	known := bg.unknown() == ""
	bg.next, bg.target = nil, 0
	if bg.down.IsZero() {
		bg.reason = breakGlassLost + fmt.Sprint(err)
	}
	bg.mu.Unlock()
	if known {
		bg.send(nil)
	}
}

// disconnected: the stream is not connected (a disconnect, a closed or no
// connection); the uses are not known until a next reading is complete.
func (bg *BreakGlass) disconnected() {
	bg.mu.Lock()
	known := bg.unknown() == ""
	bg.down = cmp.Or(bg.down, bg.now()) // since the first drop
	bg.reason = breakGlassDown + bg.down.UTC().Format(time.RFC3339)
	bg.mu.Unlock()
	if known {
		bg.send(nil)
	}
}

// Run reads BreakGlassSubject from the NATS at url until ctx ends. An
// attempt that ends is logged and made again after a wait that doubles up
// to runtimeBackoff, and starts again at one second after an attempt that
// read for runtimeBackoff or longer. While no attempt reads, the uses are
// not known and the last complete reading is kept.
func (bg *BreakGlass) Run(ctx context.Context, url string, warn compliance.WarnFunc) {
	read, sleep := bg.read, bg.sleep
	if read == nil {
		read = bg.consume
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
		began := bg.now()
		err := read(ctx, url, warn)
		if ctx.Err() != nil {
			return
		}
		bg.lost(err)
		if bg.now().Sub(began) >= runtimeBackoff {
			wait = time.Second
		}
		if warn != nil {
			warn("compliance: the break-glass uses are not read; reading again", "subject", BreakGlassSubject, "err", err, "wait", wait.String())
		}
		if !sleep(ctx, wait) {
			return
		}
		wait = min(2*wait, runtimeBackoff)
	}
}

// countedSince is the time the uses of a reading are counted from: the time of
// the first message the stream holds; of an empty stream, its creation, or
// its age limit before now when that is later.
func countedSince(info *jetstream.StreamInfo, now time.Time) time.Time {
	if info.State.Msgs > 0 {
		return info.State.FirstTime
	}
	if age := info.Config.MaxAge; age > 0 && now.Add(-age).After(info.Created) {
		return now.Add(-age)
	}
	return info.Created
}

// consume is one attempt of Run: an ordered consumer of the subject from the
// first message of the stream, read until ctx ends or the consumer fails.
// The reading is complete when it reaches the newest message of the subject.
// A lost connection ends the reading and the attempt as for the runtime
// detections (Runtime.consume).
func (bg *BreakGlass) consume(ctx context.Context, url string, warn compliance.WarnFunc) (err error) {
	attempt, endAttempt := context.WithCancelCause(ctx)
	reading, endReading := context.WithCancelCause(attempt)
	nc, err := nats.Connect(url, append(append(natsbus.SignIn(), bg.watch(reading, endReading, endAttempt)...), nats.Name("catalyst-api/break-glass-uses"), nats.Timeout(10*time.Second), nats.MaxReconnects(-1))...)
	if err != nil {
		endAttempt(nil)
		bg.disconnected()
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
	stream, err := js.Stream(reading, natsbus.StreamCatalystOrg)
	if err != nil {
		return fmt.Errorf("stream %s: %w", natsbus.StreamCatalystOrg, err)
	}
	from := countedSince(stream.CachedInfo(), bg.now())
	var target uint64
	switch newest, _, err := natsbus.Newest(reading, js, natsbus.StreamCatalystOrg, BreakGlassSubject); {
	case err == nil:
		target = newest
	case !errors.Is(err, jetstream.ErrMsgNotFound):
		return fmt.Errorf("the newest message of %s: %w", BreakGlassSubject, err)
	}
	cons, err := js.OrderedConsumer(reading, natsbus.StreamCatalystOrg, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{BreakGlassSubject},
		DeliverPolicy:  jetstream.DeliverAllPolicy,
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
	bg.begin(target, from)
	for {
		msg, err := msgs.Next()
		if cause := context.Cause(reading); cause != nil {
			return cause
		}
		if err != nil {
			return fmt.Errorf("next: %w", err)
		}
		var seq, pending uint64
		if md, err := msg.Metadata(); err == nil {
			seq, pending = md.Sequence.Stream, md.NumPending
		}
		bg.take(msg.Data(), seq, pending, warn)
	}
}

// watch is the callbacks of nats.go for an attempt (consume), as
// Runtime.watch; once its reading has ended they leave the answer as it is.
func (bg *BreakGlass) watch(reading context.Context, endReading, endAttempt context.CancelCauseFunc) []nats.Option {
	down := func(end context.CancelCauseFunc, cause error) {
		if reading.Err() == nil {
			bg.disconnected()
		}
		end(cause)
	}
	return []nats.Option{
		nats.DisconnectErrHandler(func(*nats.Conn, error) { down(endReading, errDown) }),
		nats.ReconnectHandler(func(*nats.Conn) { endAttempt(errReconnected) }),
		nats.ClosedHandler(func(*nats.Conn) { down(endAttempt, nats.ErrConnectionClosed) }),
	}
}
