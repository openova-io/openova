package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/quota"
	"github.com/openova-io/openova/core/services/shared/events"
)

const (
	// claimLease is how long an event belongs to the delivery that started on
	// it. It is longer than the longest Send (three attempts with 30 and 60
	// seconds between them) and shorter than the bus goes on delivering an event
	// again (about 20 minutes), so that a crash in the middle costs no mail.
	claimLease = 10 * time.Minute
	// doneFor is how long an event stays known as done: longer than the 14 days
	// for which the bus keeps, and so can deliver, an event.
	doneFor = 15 * 24 * time.Hour
	// ledgerTimeout is how long one question to the ledger may take.
	ledgerTimeout = 5 * time.Second
	// ledgerPrefix starts the key of every event.
	ledgerPrefix = "notification-event:"
)

// Claim is what the ledger answers to a delivery that wants to work.
type Claim int

const (
	// ClaimBusy: another delivery of this event is at work, or died there.
	ClaimBusy Claim = iota
	// ClaimMine: this delivery does the work.
	ClaimMine
	// ClaimDone: an earlier delivery has done the work.
	ClaimDone
)

// Ledger records which events have been worked on. The bus delivers an event at
// least once; the ledger makes one mail of that.
type Ledger interface {
	Claim(ctx context.Context, eventID string) (Claim, error)
	Done(ctx context.Context, eventID string) error
	Release(ctx context.Context, eventID string) error
}

// once runs work for the first delivery of an event and for no later one. A
// work that fails gives the event free again, so the next delivery repeats it.
// While the ledger does not answer nothing is sent: the bus delivers again.
func (h *Handler) once(ctx context.Context, event *events.Event, work func() error) error {
	if event.ID == "" {
		return errors.New("event without an id: it cannot be told from its next delivery")
	}
	// A shutdown must not cut the record of a mail that has just gone out.
	ctx = context.WithoutCancel(ctx)

	claim, err := h.Ledger.Claim(ctx, event.ID)
	switch {
	case err != nil:
		return fmt.Errorf("claim event %s: %w", event.ID, err)
	case claim == ClaimDone:
		slog.Info("event delivered again; its mail has gone out", "type", event.Type, "event_id", event.ID)
		return nil
	case claim == ClaimBusy:
		return fmt.Errorf("event %s is claimed by another delivery", event.ID)
	}

	if err := work(); err != nil {
		if relErr := h.Ledger.Release(ctx, event.ID); relErr != nil {
			slog.Error("event not released; its mail waits until the claim ends",
				"type", event.Type, "event_id", event.ID, "error", relErr)
		}
		return err
	}
	if err := h.Ledger.Done(ctx, event.ID); err != nil {
		// The work is done: an error here would only bring the event back.
		slog.Error("event not recorded as done", "type", event.Type, "event_id", event.ID, "error", err)
	}
	return nil
}

const (
	claimScript = `
if redis.call('SET', KEYS[1], 'claimed', 'NX', 'PX', ARGV[1]) then return {1} end
if redis.call('GET', KEYS[1]) == 'done' then return {2} end
return {0}
`
	doneScript = `
redis.call('SET', KEYS[1], 'done', 'PX', ARGV[1])
return {1}
`
	releaseScript = `
if redis.call('GET', KEYS[1]) == 'claimed' then redis.call('DEL', KEYS[1]) end
return {1}
`
)

// ValkeyLedger is the Ledger in the Valkey that the replicas share.
type ValkeyLedger struct {
	Script quota.Script
}

var _ Ledger = ValkeyLedger{}

// Claim implements Ledger.
func (l ValkeyLedger) Claim(ctx context.Context, eventID string) (Claim, error) {
	answer, err := l.eval(ctx, claimScript, eventID, claimLease)
	return Claim(answer), err
}

// Done implements Ledger.
func (l ValkeyLedger) Done(ctx context.Context, eventID string) error {
	_, err := l.eval(ctx, doneScript, eventID, doneFor)
	return err
}

// Release implements Ledger.
func (l ValkeyLedger) Release(ctx context.Context, eventID string) error {
	_, err := l.eval(ctx, releaseScript, eventID, 0)
	return err
}

func (l ValkeyLedger) eval(ctx context.Context, script, eventID string, keep time.Duration) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, ledgerTimeout)
	defer cancel()
	out, err := l.Script.Eval(ctx, script, []string{ledgerPrefix + eventID},
		[]string{strconv.FormatInt(keep.Milliseconds(), 10)})
	if err != nil {
		return 0, err
	}
	if len(out) != 1 {
		return 0, fmt.Errorf("valkey: %d values instead of 1", len(out))
	}
	return out[0], nil
}
