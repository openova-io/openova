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
	conn *pq.Listener
	due  chan struct{}

	mu      sync.Mutex
	waiting map[string]map[chan struct{}]struct{}
}

var _ Signals = (*Listener)(nil)

// Listen starts to listen on the database of dsn. It does not wait for the
// connection: a database that is away at the start is found later.
func Listen(dsn string) (*Listener, error) {
	l := &Listener{
		conn:    pq.NewListener(dsn, reconnectMin, reconnectMax, nil),
		due:     make(chan struct{}, 1),
		waiting: map[string]map[chan struct{}]struct{}{},
	}
	go l.run()
	// Listen blocks until the first connection stands, so it runs beside us.
	started := make(chan error, 1)
	go func() {
		for _, name := range []string{workDue, noticeChanged} {
			if err := l.conn.Listen(name); err != nil && !errors.Is(err, pq.ErrChannelAlreadyOpen) {
				started <- err
				return
			}
		}
		started <- nil
	}()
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

func (l *Listener) run() {
	defer l.wakeAll()
	check := time.NewTicker(pingEvery)
	defer check.Stop()
	for {
		select {
		case n, open := <-l.conn.Notify:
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
			go func() { _ = l.conn.Ping() }()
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
func (l *Listener) Close() error { return l.conn.Close() }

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
