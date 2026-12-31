package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// ArchiveLoopName is the name of the loop in Loops.
const ArchiveLoopName = "tofu-archive"

const (
	archiveInterval = time.Minute
	archiveMaxPause = time.Hour
	archiveWaiting  = "the installation has not confirmed the hand-over archive"
)

// ErrNothingToSend: the parent holds no work folder for the deployment.
var ErrNothingToSend = errors.New("the parent holds no work folder of this deployment")

// ErrReleasedFromParent: the installation refuses its parent for good.
var ErrReleasedFromParent = errors.New("the installation takes no call of its parent any more")

// ArchiveState holds what is on record about a deployment's hand-over archive.
// The zero value has recorded nothing. It is safe for concurrent use.
type ArchiveState struct {
	mu   sync.Mutex
	last *store.ArchiveDelivery
	owed int // counts Owe, so a send that began before one does not settle it
}

// Get returns what is on record, or nil. The caller does not change it.
func (s *ArchiveState) Get() *store.ArchiveDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// Set replaces what is on record.
func (s *ArchiveState) Set(d *store.ArchiveDelivery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = d
}

// Owe notes that the archive has to be sent, also where an earlier one was
// confirmed. The hand-over saves it with its own fact, so a restart before the
// first send does not lose it.
func (s *ArchiveState) Owe() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owed++
	s.last = &store.ArchiveDelivery{Waiting: archiveWaiting + " yet"}
}

// Settled is true once the installation confirmed the archive or refuses its
// parent for good, or the parent has none to send.
func (s *ArchiveState) Settled() bool { return s.Get().Settled() }

func (s *ArchiveState) asked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owed
}

// sent records the outcome of a send that began when asked() gave asked, and
// returns what was on record before it and what is now.
func (s *ArchiveState) sent(asked int, err error) (before, now *store.ArchiveDelivery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := time.Now().UTC()
	before, now = s.last, &store.ArchiveDelivery{Attempts: 1, CheckedAt: at}
	if before != nil {
		now.Attempts += before.Attempts
	}
	switch {
	case s.owed != asked:
		now.Waiting = archiveWaiting + " yet"
	case err == nil:
		now.ConfirmedAt = &at
	case errors.Is(err, ErrNothingToSend):
		now.NothingToSend = true
	case errors.Is(err, ErrReleasedFromParent):
		now.ReleasedFromParent = true
	default:
		now.Waiting = archiveWaiting + ": " + err.Error()
	}
	s.last = now
	return before, now
}

// ArchiveLoop sends one deployment's hand-over archive until the installation
// confirms it (SOV-661). It is level-triggered: the record says what is owed
// (State, Save), the receiver takes the same archive twice, and a restart
// begins with a send. It goes on after the hand-over, as InstallationLoop does,
// and ends on the confirmation, on the answer that the installation is released
// from its parent, or when the record is no longer due.
type ArchiveLoop struct {
	Loops    *Loops
	Log      *slog.Logger
	ID       string
	Interval time.Duration // the first pause; zero = one minute
	State    *ArchiveState

	// Send sends the archive once and returns nil when the installation
	// confirmed it, ErrNothingToSend when there is none, and
	// ErrReleasedFromParent when the installation refuses its parent for good.
	Send func() error
	// Due is false once there is no installation to send to: the record is
	// gone, its wipe was asked for, or the installation released the parent.
	Due func() bool
	// Save writes the record with State.
	Save func()
}

// Run sends until nothing is owed any more or the record is no longer due.
// Where the loop of this deployment runs already, Run returns at once; that
// loop then sees an Owe that came before the call.
func (l ArchiveLoop) Run() {
	for l.Due() && !l.State.Settled() && l.run() {
	}
}

// run is one life of the loop. It is false where the loop runs already or
// panicked. Run looks at the record once more after a true: an Owe may have
// come after the last send, while this loop still stood in Loops.
func (l ArchiveLoop) run() (ended bool) {
	wake, started := l.Loops.Start(l.ID, ArchiveLoopName)
	if !started {
		return false
	}
	defer l.Loops.Stop(l.ID, ArchiveLoopName)
	defer func() {
		if r := recover(); r != nil {
			l.Log.Error("tofu-archive: panic recovered", "id", l.ID, "panic", r)
		}
	}()
	interval := l.Interval
	if interval <= 0 {
		interval = archiveInterval
	}
	for failures := 0; l.Due() && !l.send(); failures++ {
		_ = Wait(context.Background(), Backoff(interval, archiveMaxPause, failures), wake)
	}
	return true
}

// send is one send with its outcome on record. It logs what changed and
// reports whether nothing is owed any more.
func (l ArchiveLoop) send() bool {
	asked := l.State.asked()
	before, now := l.State.sent(asked, l.Send())
	switch {
	case now.ConfirmedAt != nil:
		l.Log.Info("tofu-archive: the installation confirmed the hand-over archive", "id", l.ID, "attempts", now.Attempts)
	case now.NothingToSend:
		l.Log.Info("tofu-archive: the parent holds no work folder; nothing to send", "id", l.ID)
	case now.ReleasedFromParent:
		l.Log.Info("tofu-archive: the installation is released from its parent and takes no archive; nothing more is sent", "id", l.ID)
	case before == nil || before.Waiting != now.Waiting:
		l.Log.Warn("tofu-archive: not confirmed; sent again", "id", l.ID, "waiting", now.Waiting, "attempts", now.Attempts)
	}
	// A record that was deleted or released during the send is not written back.
	if l.Due() {
		l.Save()
	}
	return now.Settled()
}
