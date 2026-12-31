package signinmail

import (
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Patience is how long Deliver holds the sign-in page for the outcome of the
// mail. The send itself goes on. A var, so that a test shortens it.
var Patience = 5 * time.Second

// Deliver sends the code and waits Patience for the outcome, not longer: a slow
// way to the mail service is no failure. It answers nil when the mail was
// handed over, ErrUnconfirmed while nobody knows, and otherwise the failure.
// takeBack runs once when the mail failed, also when that shows only after
// Deliver has answered; it never runs while the mail may still go out. A failure
// after the answer is what HandleLateFailure tells the waiting page.
func Deliver(log *slog.Logger, send func(to, pin string) error, to, pin, requestID string, takeBack func()) error {
	settled := make(chan error, 1)
	go func() {
		// A panic here would end the process. How far the send came is unknown.
		// Only the type is told: the value could hold the code or the address.
		defer func() {
			if p := recover(); p != nil {
				settled <- fmt.Errorf("%w: the send panicked with a %T", ErrUnconfirmed, p)
			}
		}()
		settled <- send(to, pin)
	}()

	timer := time.NewTimer(Patience)
	defer timer.Stop()
	select {
	case err := <-settled:
		if errors.Is(err, ErrUnconfirmed) {
			log.Error("sign-in code: the mail's outcome stays unknown, the code stays valid", "requestID", requestID, "err", err)
		} else if err != nil {
			takeBack()
		}
		return err
	case <-timer.C:
		log.Warn("sign-in code: no answer about the mail yet, the code stays valid", "requestID", requestID)
		go follow(log, settled, requestID, takeBack)
		return ErrUnconfirmed
	}
}

// follow reads the outcome of a send that outlasted Patience.
func follow(log *slog.Logger, settled <-chan error, requestID string, takeBack func()) {
	switch err := <-settled; {
	case err == nil:
		log.Info("sign-in code: dispatched late", "requestID", requestID)
	case errors.Is(err, ErrUnconfirmed):
		log.Error("sign-in code: the mail's outcome stays unknown, the code stays valid", "requestID", requestID, "err", err)
	default:
		// The code goes first: a page told of the failure may ask for a new one at once.
		takeBack()
		lateFailures.add(requestID)
		log.Error("sign-in code: the send failed after the page was answered, the code is taken back", "requestID", requestID, "err", err)
	}
}
