package mail

import (
	"sync"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/clock"
)

const (
	breakerLimit = 5                // failures in a row that open the breaker
	breakerPause = 30 * time.Second // how long it stays open
)

// breaker keeps a mail server that does not answer from being asked for every
// waiting notice. After the pause exactly one attempt goes through: its result
// closes the breaker or starts the next pause.
type breaker struct {
	clock clock.Clock

	mu       sync.Mutex
	failures int
	until    time.Time // zero while closed
	trial    bool      // the one attempt after the pause is under way
}

// enter returns 0 when an attempt may start, else the time to wait.
func (b *breaker) enter() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until.IsZero() {
		return 0
	}
	if left := b.until.Sub(b.clock.Now()); left > 0 {
		return left
	}
	if b.trial {
		return time.Second
	}
	b.trial = true
	return 0
}

// leave records the end of an attempt that enter let through.
func (b *breaker) leave(serverAnswered bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if serverAnswered {
		b.failures, b.until, b.trial = 0, time.Time{}, false
		return
	}
	b.failures++
	if b.trial || b.failures >= breakerLimit {
		b.until = b.clock.Now().Add(breakerPause)
	}
	b.trial = false
}

// abandon ends an attempt that the caller gave up: it says nothing about the
// server.
func (b *breaker) abandon() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trial = false
}
