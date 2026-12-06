package compliance

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// The change stream, route R19 (CMP-045). Every frame carries an id line with
// its sequence number. A change frame is a hint: it names the cluster, the
// scopes whose rows changed and the kinds of change, and the browser refetches
// the queries of those scopes. A subscriber whose buffer is full loses every
// frame it holds and receives one resync frame, which means "refetch
// everything". There is no replay. The score frames of the aggregator are
// sent as before, with the id line added, until their last reader goes.

// ChangeWindow is how long the stream gathers the changed scopes of one
// cluster before it sends them as one change frame: a scope that changes
// several times within the window is named once.
const ChangeWindow = 250 * time.Millisecond

// The kinds of a change frame.
const (
	KindFinding  = "finding"
	KindDecision = "decision"
	KindPolicy   = "policy"
	KindRuntime  = "runtime"
	KindModel    = "model"
	KindProducer = "producer" // a producer of a region turned stale with no new event (CMP-150)
	KindUsage    = "usage"    // the memory usage of a window was read (CMP-170)
)

// The event names of the frames the stream writes itself.
const (
	EventChange = "change"
	EventResync = "resync"
)

// ScopeRef names one scope: the scope and its id as the posture routes take
// them in scope and scopeId.
type ScopeRef struct {
	Scope string `json:"scope"`
	ID    string `json:"id"`
}

// Frame is one event of the stream.
type Frame struct {
	Seq   uint64
	Event string
	Data  []byte // the JSON of the data line
	Scope string // the scope of a score frame, compared by the route's ?scope= filter; "" passes every filter
}

// write writes f as one text/event-stream event.
func (f Frame) write(w io.Writer) error {
	_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", f.Seq, f.Event, f.Data)
	return err
}

type subscriber struct {
	clusters map[string]bool // the clusters whose frames it receives; nil: every cluster
	ch       chan Frame
}

type pendingChange struct {
	scopes map[ScopeRef]bool
	kinds  map[string]bool
}

// Stream sends frames to the subscribers of the stream route. It is safe for
// concurrent use. Every send holds one lock, so the frames of a subscriber
// arrive in the order of their sequence numbers.
type Stream struct {
	buffer int
	window time.Duration
	after  func(time.Duration, func()) func() bool // time.AfterFunc and its Stop; a test fires it by hand

	mu      sync.Mutex
	seq     uint64
	nextID  int64
	subs    map[int64]*subscriber
	pending map[string]*pendingChange // the changes of each cluster gathered in its open window
	wakes   map[string]wake           // the instant Wake set for each cluster, and its one timer
}

// wake is the instant Wake set for a cluster and the Stop of its timer.
type wake struct {
	at   time.Time
	stop func() bool
}

// NewStream returns a stream whose subscribers each buffer up to buffer
// frames (at least one).
func NewStream(buffer int) *Stream {
	return &Stream{
		buffer:  max(buffer, 1),
		window:  ChangeWindow,
		after:   func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop },
		subs:    map[int64]*subscriber{},
		pending: map[string]*pendingChange{},
		wakes:   map[string]wake{},
	}
}

// Subscribe returns the frames of the clusters (none, or "", for every
// cluster) and the function that ends the subscription. The channel is never
// closed: a send that races the end would panic.
func (s *Stream) Subscribe(clusters ...string) (<-chan Frame, func()) {
	ch := make(chan Frame, s.buffer)
	var only map[string]bool
	for _, c := range clusters {
		if c == "" {
			only = nil
			break
		}
		if only == nil {
			only = map[string]bool{}
		}
		only[c] = true
	}
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.subs[id] = &subscriber{clusters: only, ch: ch}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subs, id)
		s.mu.Unlock()
	}
}

// Next returns a frame of the event with the JSON of v and the next sequence
// number, for one subscriber only: the snapshot a new connection starts with.
func (s *Stream) Next(event string, v any) (Frame, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return Frame{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	return Frame{Seq: s.seq, Event: event, Data: data}, nil
}

// Publish sends a frame of the event with the JSON of v to the subscribers
// of the cluster. scope is the scope this frame carries for the route's filter.
func (s *Stream) Publish(cluster, event, scope string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.send(cluster, Frame{Seq: s.seq, Event: event, Data: data, Scope: scope})
	return nil
}

// send gives f to every subscriber of the cluster without blocking. s.mu is
// held. A subscriber whose buffer is full loses the frames it holds and f,
// and gets one resync frame with a sequence number of its own.
func (s *Stream) send(cluster string, f Frame) {
	for _, sub := range s.subs {
		if sub.clusters != nil && !sub.clusters[cluster] {
			continue
		}
		select {
		case sub.ch <- f:
			continue
		default:
		}
		for drained := false; !drained; {
			select {
			case <-sub.ch:
			default:
				drained = true
			}
		}
		s.seq++
		sub.ch <- Frame{Seq: s.seq, Event: EventResync, Data: fmt.Appendf(nil, `{"seq":%d}`, s.seq)}
	}
}

// Changed notes that the rows of the scopes changed in the cluster, for the
// kind. The first change of a cluster opens its window; when the window ends
// one change frame names every scope and kind noted in it.
func (s *Stream) Changed(cluster, kind string, scopes []ScopeRef) {
	if len(scopes) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending[cluster]
	if p == nil {
		p = &pendingChange{scopes: map[ScopeRef]bool{}, kinds: map[string]bool{}}
		s.pending[cluster] = p
		s.after(s.window, func() { s.flush(cluster) })
	}
	p.kinds[kind] = true
	for _, sc := range scopes {
		p.scopes[sc] = true
	}
}

// Wake notes a change of kind producer in the cluster, naming the Sovereign,
// at the instant at (now is the time of the call): route R18 sets when a
// producer turns stale (CMP-150). The instant set last stands (a zero one
// drops it), so a frame is sent only when a producer's state changes; the
// timer of an instant moved or dropped is stopped, so a cluster has one.
func (s *Stream) Wake(cluster string, at, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, set := s.wakes[cluster]
	if set && w.at.Equal(at) {
		return
	}
	if set {
		w.stop()
		delete(s.wakes, cluster)
	}
	if at.IsZero() {
		return
	}
	stop := s.after(at.Sub(now), func() {
		s.mu.Lock()
		due := s.wakes[cluster].at.Equal(at) // a Stop may come after the timer fired
		if due {
			delete(s.wakes, cluster)
		}
		s.mu.Unlock()
		if due {
			s.Changed(cluster, KindProducer, []ScopeRef{{Scope: ScopeSovereign}})
		}
	})
	s.wakes[cluster] = wake{at: at, stop: stop}
}

// scopeOrder orders the scopes of a change frame from the narrowest to the widest.
var scopeOrder = map[string]int{ScopeWorkload: 0, ScopeNamespace: 1, ScopeApplication: 2, ScopeEnvironment: 3, ScopeOrganization: 4, ScopeSovereign: 5}

// flush sends the change frame of the cluster's window and closes the window.
func (s *Stream) flush(cluster string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending[cluster]
	delete(s.pending, cluster)
	if p == nil {
		return
	}
	body := struct {
		Seq     uint64     `json:"seq"`
		Cluster string     `json:"cluster"`
		Scopes  []ScopeRef `json:"scopes"`
		Kinds   []string   `json:"kinds"`
	}{Cluster: cluster}
	for sc := range p.scopes {
		body.Scopes = append(body.Scopes, sc)
	}
	sort.Slice(body.Scopes, func(i, j int) bool {
		a, b := body.Scopes[i], body.Scopes[j]
		if scopeOrder[a.Scope] != scopeOrder[b.Scope] {
			return scopeOrder[a.Scope] < scopeOrder[b.Scope]
		}
		return a.ID < b.ID
	})
	for k := range p.kinds {
		body.Kinds = append(body.Kinds, k)
	}
	sort.Strings(body.Kinds)
	s.seq++
	body.Seq = s.seq
	data, _ := json.Marshal(body) // a struct of strings and numbers always encodes
	s.send(cluster, Frame{Seq: s.seq, Event: EventChange, Data: data})
}

// stream is route R19: text/event-stream of the regions of the request (CMP-150:
// the posture routes sum them). It starts
// with a comment line and the snapshot frame, then writes every frame of the
// cluster and a ping comment every heartbeat. ?scope= keeps, of the frames
// that carry a scope (the score frames), those of that scope.
func (d Deps) stream(w http.ResponseWriter, r *http.Request) {
	t, ok := d.target(w, r)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	scopeFilter := strings.TrimSpace(r.URL.Query().Get("scope"))

	ch, unsub := t.Stream.Subscribe(t.regions()...)
	defer unsub()
	if _, err := fmt.Fprintf(w, ": connected cluster=%s\n\n", t.Cluster); err != nil {
		return
	}
	if t.Snapshot != nil {
		f, err := t.Stream.Next("snapshot", t.Snapshot())
		if err != nil || f.write(w) != nil {
			return
		}
	}
	flusher.Flush()

	ping := time.NewTicker(t.Heartbeat)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if _, err := fmt.Fprintf(w, ": ping %d\n\n", time.Now().Unix()); err != nil {
				return
			}
		case f := <-ch:
			if scopeFilter != "" && f.Scope != "" && f.Scope != scopeFilter {
				continue
			}
			if f.write(w) != nil {
				return
			}
		}
		flusher.Flush()
	}
}
