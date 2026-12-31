package endedsessions

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

const (
	retryFirst = time.Second
	retryMax   = 30 * time.Second
)

// EndPersonUntilWritten is EndPerson for a change that is already made: it
// follows the change, so there is nothing left to refuse. It tries once before
// it returns. When the record cannot be reached, it goes on in the background,
// less and less often, until the entry is written or Lifetime has passed: by
// then every session given before the change has run out.
//
// While the record cannot be read, Check fails closed and accepts no session. A
// store that still answers reads but refuses writes is different: there the old
// sessions are accepted until the entry is written.
//
// Ending twice is harmless: the entry only moves to a later time. A process that
// stops before the entry is written tries no more.
func (r *Record) EndPersonUntilWritten(ctx context.Context, log *slog.Logger, person string) {
	err := r.EndPerson(ctx, person)
	if err == nil {
		return
	}
	log.Error("the sessions of a person whose access was changed could not be ended", "err", err, "retried", errors.Is(err, ErrUnavailable))
	if errors.Is(err, ErrUnavailable) {
		go r.retryEndPerson(context.WithoutCancel(ctx), log, person)
	}
}

func (r *Record) retryEndPerson(ctx context.Context, log *slog.Logger, person string) {
	ctx, cancel := context.WithTimeout(ctx, Lifetime)
	defer cancel()
	for wait := retryFirst; ; wait = min(2*wait, retryMax) {
		select {
		case <-ctx.Done():
			log.Error("the sessions of a person whose access was changed were never written as ended; they have run out by now")
			return
		case <-time.After(wait):
		}
		if err := r.EndPerson(ctx, person); err == nil {
			log.Info("the sessions of a person whose access was changed are ended")
			return
		}
	}
}
