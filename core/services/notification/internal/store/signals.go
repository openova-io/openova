package store

import (
	"errors"
	"sync"
	"time"

	"github.com/lib/pq"
)

// The listener's pause between two tries to connect, and how often it proves
// that its connection still answers.
const (
	reconnectMin = 200 * time.Millisecond
	reconnectMax = 10 * time.Second
	pingEvery    = time.Minute
)

// Listener is the Signals over PostgreSQL's LISTEN. While its connection is
// away no signal comes; when it is back every waiter is woken once, because a
// signal may have been missed.
type Listener struct {
	address func() (string, error)
	refused chan struct{}
	due     chan struct{}
	stopped chan struct{}
	stop    sync.Once

	mu      sync.Mutex
	conn    *pq.Listener
	dsn     string
	waiting map[string]map[chan struct{}]struct{}
}

var _ Signals = (*Listener)(nil)

// Listen starts to listen on the database of address. It does not wait for the
// connection: a database that is away at the start is found later. The address
// is asked again whenever a connection is refused, because the password in it is
// replaced while the service runs.
func Listen(address func() (string, error)) (*Listener, error) {
	dsn, err := address()
	if err != nil {
		return nil, err
	}
	l := &Listener{
		address: address,
		refused: make(chan struct{}, 1),
		due:     make(chan struct{}, 1),
		stopped: make(chan struct{}),
		waiting: map[string]map[chan struct{}]struct{}{},
	}
	started := l.connect(dsn)
	go l.run()
	select {
	case err := <-started:
		if err != nil {
			_ = l.Close()
			return nil, errors.New("store: listen for signals")
		}
	case <-time.After(2 * time.Second):
	}
	return l, nil
}

// connect replaces the connection by one to dsn. The answer comes when both
// channels are listened to.
func (l *Listener) connect(dsn string) <-chan error {
	conn := pq.NewListener(dsn, reconnectMin, reconnectMax, func(e pq.ListenerEventType, _ error) {
		if e != pq.ListenerEventConnectionAttemptFailed {
			return
		}
		select {
		case l.refused <- struct{}{}:
		default:
		}
	})
	l.mu.Lock()
	old := l.conn
	l.conn, l.dsn = conn, dsn
	l.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	// Listen blocks until the first connection stands, so it runs beside us.
	started := make(chan error, 1)
	go func() {
		for _, name := range []string{workDue, noticeChanged} {
			if err := conn.Listen(name); err != nil && !errors.Is(err, pq.ErrChannelAlreadyOpen) {
				started <- err
				return
			}
		}
		started <- nil
	}()
	return started
}

// renew connects with the address of now when it is another one.
func (l *Listener) renew() {
	dsn, err := l.address()
	if err != nil {
		return // the next refused try asks again
	}
	l.mu.Lock()
	same := dsn == l.dsn
	l.mu.Unlock()
	if !same {
		l.connect(dsn)
		// What was signalled between the two connections is lost.
		l.wakeWork()
		l.wakeAll()
	}
}

func (l *Listener) current() *pq.Listener {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.conn
}

func (l *Listener) run() {
	defer l.wakeAll()
	check := time.NewTicker(pingEvery)
	defer check.Stop()
	for {
		conn := l.current()
		select {
		case <-l.stopped:
			return
		case <-l.refused:
			l.renew()
		case n, open := <-conn.Notify:
			switch {
			case !open:
				return
			case n == nil: // connected again
				l.wakeWork()
				l.wakeAll()
			case n.Channel == workDue:
				l.wakeWork()
			case n.Channel == noticeChanged:
				l.wake(n.Extra)
			}
		case <-check.C:
			// A connection that died without a word is found only by using it.
			// The listener then connects again by itself.
			go func() { _ = conn.Ping() }()
		}
	}
}

// WorkDue has one waiting signal at most: it says "look", not how much.
func (l *Listener) WorkDue() <-chan struct{} { return l.due }

// Changed returns a channel closed at the notice's next change of state, and a
// function that stops listening.
func (l *Listener) Changed(noticeID string) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.waiting[noticeID] == nil {
		l.waiting[noticeID] = map[chan struct{}]struct{}{}
	}
	l.waiting[noticeID][ch] = struct{}{}
	return ch, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.waiting[noticeID], ch)
		if len(l.waiting[noticeID]) == 0 {
			delete(l.waiting, noticeID)
		}
	}
}

// Close stops listening.
func (l *Listener) Close() error {
	l.stop.Do(func() { close(l.stopped) })
	return l.current().Close()
}

func (l *Listener) wakeWork() {
	select {
	case l.due <- struct{}{}:
	default:
	}
}

func (l *Listener) wake(noticeID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ch := range l.waiting[noticeID] {
		close(ch)
	}
	delete(l.waiting, noticeID)
}

func (l *Listener) wakeAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, set := range l.waiting {
		for ch := range set {
			close(ch)
		}
		delete(l.waiting, id)
	}
}
