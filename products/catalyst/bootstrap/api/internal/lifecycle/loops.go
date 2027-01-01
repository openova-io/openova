// The standing loops of the parent (SOV-340).
//
// The parent runs loops of its own for a child it provisioned: they dial the
// child's clusters on a period. Each such loop ends when that child's hand-over
// completes, and Loops is the one list of the loops that run now: a loop adds
// itself when it starts and removes itself when it returns, so a reader (the
// custody report, a test) asks Standing and reads what runs, never a flag.
//
// Two loops are the exception and go on after the hand-over, until the
// installation has what it was promised, or is wiped or released:
// InstallationLoop (SEC-613) until every region holds the installation
// document, ArchiveLoop (SOV-661) until the installation confirmed the hand-over
// archive. While they run, Standing lists them.
package lifecycle

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// Loops is the list of the loops that run now, per deployment, and the context
// a loop of the list runs under to end with the server (End). The zero value is
// an empty list ready to use. It is safe for concurrent use.
type Loops struct {
	mu      sync.Mutex
	running map[string]map[string]standing
	ctx     context.Context // made by the first Context or End
	cancel  context.CancelFunc
}

// standing is one loop that runs now.
type standing struct {
	wake chan struct{} // Wake signals it
	done chan struct{} // Stop closes it
}

// Context ends when the process stops (End). A loop takes its waits and its
// passes from it; what else ends the loop is the loop's own to read.
func (l *Loops) Context() context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.context()
}

// context is Context for a caller that holds l.mu.
func (l *Loops) context() context.Context {
	if l.ctx == nil {
		l.ctx, l.cancel = context.WithCancel(context.Background())
	}
	return l.ctx
}

// End is the stop of the process: it ends Context, lets no loop start any more,
// and waits until every loop of the given names, of any deployment, has
// returned. It reports false when ctx ended before the last of them.
func (l *Loops) End(ctx context.Context, names ...string) bool {
	l.mu.Lock()
	l.context()
	l.cancel()
	var waitFor []chan struct{}
	for _, loops := range l.running {
		for _, name := range names {
			if loop, ok := loops[name]; ok {
				waitFor = append(waitFor, loop.done)
			}
		}
	}
	l.mu.Unlock()
	for _, done := range waitFor {
		select {
		case <-done:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// Start adds the loop name of deployment id and returns the channel that Wake
// signals. ok is false, and nothing is added, when that loop runs already or
// after End: the caller then returns at once, so a deployment never has two
// copies of one loop.
func (l *Loops) Start(id, name string) (wake <-chan struct{}, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, running := l.running[id][name]; running || l.context().Err() != nil {
		return nil, false
	}
	if l.running == nil {
		l.running = map[string]map[string]standing{}
	}
	if l.running[id] == nil {
		l.running[id] = map[string]standing{}
	}
	loop := standing{wake: make(chan struct{}, 1), done: make(chan struct{})}
	l.running[id][name] = loop
	return loop.wake, true
}

// Stop removes the loop name of deployment id. The loop calls it as it returns.
func (l *Loops) Stop(id, name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if loop, ok := l.running[id][name]; ok {
		close(loop.done)
	}
	delete(l.running[id], name)
	if len(l.running[id]) == 0 {
		delete(l.running, id)
	}
}

// Wake cuts short the wait of every loop of deployment id, so that it reads
// the record again now: the hand-over calls it once the completed hand-over is
// persisted. It never blocks; a loop that is not waiting finds the
// signal at its next wait.
func (l *Loops) Wake(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, loop := range l.running[id] {
		select {
		case loop.wake <- struct{}{}:
		default:
		}
	}
}

// Standing returns the names of the loops of deployment id that run now,
// sorted. It is empty, never nil, when none runs.
func (l *Loops) Standing(id string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.running[id]))
	for name := range l.running[id] {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// HandoverState is what a loop of the parent reads of a child's hand-over.
type HandoverState int

const (
	// HandoverNotKnown: the deployment cannot tell. It has no result, or it
	// holds the hand-over as fired and not as completed. The loop neither ends
	// nor acts: it skips the pass, sends nothing to the child, logs a
	// warning and reads again at the next pass.
	HandoverNotKnown HandoverState = iota
	// HandoverNotDone: the child is the parent's to tend. The loop goes on.
	HandoverNotDone
	// HandoverDone: HandoverCompletedAt is set. The loop ends for good.
	HandoverDone
)

// String names the state for a log line.
func (s HandoverState) String() string {
	switch s {
	case HandoverNotDone:
		return "not-handed-over"
	case HandoverDone:
		return "handed-over"
	default:
		return "not-known"
	}
}

// ReadHandover reads the hand-over state of a deployment from its result. The
// caller holds the record's lock.
func ReadHandover(res *provisioner.Result) HandoverState {
	switch {
	case res == nil:
		return HandoverNotKnown
	case res.HandoverCompletedAt != nil:
		return HandoverDone
	case res.HandoverFiredAt != nil:
		return HandoverNotKnown
	default:
		return HandoverNotDone
	}
}

// Pass is what a standing loop of the parent does at its next pass.
type Pass int

const (
	PassRun  Pass = iota // dial the child as before
	PassSkip             // dial nothing; read the record again at the next pass
	PassEnd              // return: the loop is over for this child for good
)

// NextPass says what loop of deployment id does at its next pass, given the
// hand-over state it read of THAT deployment's record, and logs an end or a
// skip:
//
//	handed over     PassEnd: info "standing loop ended ..."; after a restart
//	                of the parent it ends again at its first read
//	not handed over PassRun
//	not known       PassSkip: warn "standing loop pass skipped ..."; the loop
//	                stays in Loops and reads again at its next pass
func NextPass(log *slog.Logger, id, loop string, state HandoverState) Pass {
	switch state {
	case HandoverDone:
		log.Info("standing loop ended: the Sovereign is handed over, this loop sends it nothing more",
			"id", id, "loop", loop, "handover", state.String())
		return PassEnd
	case HandoverNotDone:
		return PassRun
	default:
		log.Warn("standing loop pass skipped: the hand-over state of the Sovereign cannot be read, so nothing is sent to it; the loop reads it again at its next pass",
			"id", id, "loop", loop, "handover", state.String())
		return PassSkip
	}
}

// Caught runs one pass of a standing loop and turns a panic in it into the
// pass's error, so that the loop goes on at its next pause as after any other
// failed pass, instead of ending until a restart. What the pass computed before
// the panic is the caller's to ignore.
func Caught(log *slog.Logger, id, loop string, pass func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("standing loop: pass panicked, panic recovered; the loop goes on", "id", id, "loop", loop, "panic", r,
				"stack", string(debug.Stack()))
			err = fmt.Errorf("the pass panicked: %v", r)
		}
	}()
	return pass()
}

// LogPanic, deferred by a standing loop itself, logs a panic outside a pass:
// that one ends the loop, never the process.
func LogPanic(log *slog.Logger, id, loop string) {
	if r := recover(); r != nil {
		log.Error("standing loop ended: panic recovered outside a pass", "id", id, "loop", loop, "panic", r)
	}
}

// Wait waits d, or until wake is signalled (Loops.Wake), or until ctx ends;
// then it returns ctx.Err(). A nil wake waits the full d.
func Wait(ctx context.Context, d time.Duration, wake <-chan struct{}) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	case <-wake:
	}
	return ctx.Err()
}
