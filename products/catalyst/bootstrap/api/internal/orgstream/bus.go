package orgstream

import (
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// BusSubjects are the events of the provision record of an Organization
// (docs/contracts/C3-event-subjects.yaml); their legacy envelope
// (core/services/shared/events) names it in tenant_id.
var BusSubjects = []string{"catalyst.provision.*", "catalyst.tenant.app_install_requested", "catalyst.tenant.app_uninstall_requested"}

// A bus server that stops answering without closing the socket is noticed
// by the client's pings only: nats.go pings every busPingInterval and
// declares the connection stale at the tick that finds busMaxPingsOut pings
// unanswered, so at most busStaleBound after the server's last answer. The
// disconnect then ends every open stream and the Bus is not live.
const (
	busPingInterval = 10 * time.Second
	busMaxPingsOut  = 2
	busStaleBound   = busPingInterval * (busMaxPingsOut + 1) // 30 s
)

// Bus is the one subscription of this process to BusSubjects, fanned out in
// memory to the open streams of the Organization an event names. Core NATS
// on one connection, no queue group (each replica serves its own streams),
// no JetStream consumer: nothing durable, nothing acknowledged, so it holds
// back no subject and no other consumer. An event only says "read again".
// A page is either connected and told of every change or disconnected and
// on its fallback read: whenever the Bus may have missed an event (a lost
// connection, a stale one, any asynchronous error such as a slow consumer)
// it is not live and every open stream ends, and the clients reconnect and
// read on the ready frame.
type Bus struct {
	mu        sync.Mutex
	log       *slog.Logger
	live      bool
	gen       uint64 // counts the losses; a confirmation asked before one raises nothing
	lost      chan struct{}
	streams   map[string]map[chan struct{}]bool
	nc        *nats.Conn
	subs      map[string]*nats.Subscription
	unread    map[string]int // events that name no Organization, by subject
	logged    map[string]time.Time
	admitting func()        // a test's hook: runs in Join, under the lock, before the admission
	opts      []nats.Option // a test's options, applied after the Bus's own
}

// NewBus returns a Bus that is not live until Start subscribes.
func NewBus() *Bus {
	return &Bus{log: slog.New(slog.DiscardHandler), lost: make(chan struct{}), streams: map[string]map[chan struct{}]bool{},
		subs: map[string]*nats.Subscription{}, unread: map[string]int{}, logged: map[string]time.Time{}}
}

// Start connects to url (retrying for ever) and subscribes; it returns the
// function that closes the connection. With no url the Bus stays not live.
func (b *Bus) Start(log *slog.Logger, url string) func() {
	if url == "" {
		log.Warn("organization stream: CATALYST_NATS_URL is empty; the stream refuses with 503")
		return func() {}
	}
	b.log = log
	var subscribed atomic.Bool
	// confirm makes the Bus live once the server answered a round trip after
	// the subscriptions (a reconnect sends them again before its handler
	// runs), unless a loss came after it was asked.
	confirm := func(nc *nats.Conn) {
		if subscribed.Load() {
			gen := b.generation()
			go func() {
				if nc.Flush() == nil {
					b.up(gen)
				}
			}()
		}
	}
	nc, err := nats.Connect(url, append([]nats.Option{nats.Name("catalyst-api-org-stream"), nats.RetryOnFailedConnect(true), nats.MaxReconnects(-1), nats.ReconnectWait(2 * time.Second),
		nats.PingInterval(busPingInterval), nats.MaxPingsOutstanding(busMaxPingsOut),
		nats.ConnectHandler(confirm), nats.ReconnectHandler(confirm),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) { b.down("the bus connection is lost", err) }),
		nats.ClosedHandler(func(*nats.Conn) { b.down("the bus connection is closed", nil) }),
		// Any asynchronous error ends the open streams. nats.go reports a slow
		// consumer once per episode and nothing when it ends, so that
		// subscription is made again: a new one starts with no episode, and
		// its first dropped event is reported again.
		nats.ErrorHandler(func(nc *nats.Conn, sub *nats.Subscription, err error) {
			b.down("the bus reported an error", err)
			if sub == nil || b.subscribe(nc, sub.Subject, sub) {
				confirm(nc)
			}
		})}, append(natsbus.SignIn(), b.opts...)...)...)
	if err != nil {
		log.Error("organization stream: cannot connect to the bus", "err", err)
		return func() {}
	}
	b.mu.Lock()
	b.nc = nc
	b.mu.Unlock()
	for _, s := range BusSubjects {
		if !b.subscribe(nc, s, nil) {
			nc.Close()
			return func() {}
		}
	}
	subscribed.Store(true)
	if nc.IsConnected() {
		confirm(nc)
	}
	return nc.Close
}

// subscribe subscribes to subject, in place of old if there is one.
func (b *Bus) subscribe(nc *nats.Conn, subject string, old *nats.Subscription) bool {
	if old != nil {
		_ = old.Unsubscribe()
	}
	sub, err := nc.Subscribe(subject, func(m *nats.Msg) { b.deliver(m.Subject, m.Data) })
	if err != nil {
		b.log.Error("organization stream: cannot subscribe", "subject", subject, "err", err)
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subs[subject] = sub
	return true
}

func (b *Bus) generation() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gen
}

// up makes the Bus live unless a loss came after gen; it never lowers it.
func (b *Bus) up(gen uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if gen == b.gen {
		b.live = true
	}
}

// down marks the Bus not live and ends every open stream under the lock
// that admits a stream, so no stream is open while the Bus is not live.
func (b *Bus) down(why string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, s := range b.streams {
		n += len(s)
	}
	b.live, b.gen, b.streams = false, b.gen+1, map[string]map[chan struct{}]bool{}
	close(b.lost)
	b.lost = make(chan struct{})
	b.log.Warn("organization stream: "+why+"; every open stream ends and its page reads again", "streams", n, "err", err)
}

// Join registers a stream of the Organization id: sig signals an event that
// names it, lost closes when the Bus is no longer live; ok is false while
// the Bus is not live.
func (b *Bus) Join(id string) (sig, lost <-chan struct{}, leave func(), ok bool) {
	if b == nil {
		return nil, nil, func() {}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.live {
		return nil, nil, func() {}, false
	}
	if b.admitting != nil {
		b.admitting()
	}
	ch := make(chan struct{}, 1)
	if b.streams[id] == nil {
		b.streams[id] = map[chan struct{}]bool{}
	}
	b.streams[id][ch] = true
	return ch, b.lost, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if delete(b.streams[id], ch); len(b.streams[id]) == 0 {
			delete(b.streams, id)
		}
	}, true
}

// deliver signals the streams of the Organization an event names; one
// signal pending per stream is enough. Only tenant_id is read. An event
// that names none is counted and logged, at most one line per subject a
// minute, never its payload.
func (b *Bus) deliver(subject string, data []byte) {
	var ev struct {
		TenantID string `json:"tenant_id"`
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if json.Unmarshal(data, &ev) != nil || ev.TenantID == "" {
		b.unread[subject]++
		if now := time.Now(); now.Sub(b.logged[subject]) >= time.Minute {
			b.logged[subject] = now
			b.log.Warn("organization stream: an event names no Organization; no stream is told of it", "subject", subject, "count", b.unread[subject])
		}
		return
	}
	for ch := range b.streams[ev.TenantID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
