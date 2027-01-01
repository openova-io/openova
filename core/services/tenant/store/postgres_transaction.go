package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"time"

	"github.com/lib/pq"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/outbox"
)

const (
	// attempts is how often a transaction runs at most, and firstRepeat the
	// pause after the first one; each later pause is twice as long, and each is
	// stretched by chance, so that two that collided do not meet again.
	attempts    = 4
	firstRepeat = 50 * time.Millisecond

	// attemptLimit ends one attempt whose database does not answer. It is
	// longer than the steps of a launch wait for anything.
	attemptLimit = 15 * time.Second

	// lockWait is how long a statement waits for the lock of an Organization.
	lockWait = "2s"
)

// transaction is one attempt of a change.
type transaction struct {
	tables *Tables
	tx     *sql.Tx
	// lost is the first error of the database. It has ended the transaction,
	// whatever the steps make of it.
	lost error
	// after runs when the transaction is committed.
	after []func()
	// number and server name the transaction at the database (committed).
	number, server string
}

func (tx *transaction) exec(ctx context.Context, query string, args ...any) (int64, error) {
	result, err := tx.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, tx.ends(err)
	}
	return result.RowsAffected()
}

// ends notes an error of the database.
func (tx *transaction) ends(err error) error {
	if tx.lost == nil {
		tx.lost = err
	}
	return err
}

// carried is the key of the transaction that a context carries. The steps of a
// launch are functions that know only LaunchWrites, and an event of a launch is
// published by its sender: they find the transaction they belong to there.
type carried struct{}

func carry(ctx context.Context, tx *transaction) context.Context {
	return context.WithValue(ctx, carried{}, tx)
}

// transactionOf is the transaction of this store that ctx carries, nil for none.
func (s *Tables) transactionOf(ctx context.Context) *transaction {
	if tx, _ := ctx.Value(carried{}).(*transaction); tx != nil && tx.tables == s {
		return tx
	}
	return nil
}

// write runs steps in the transaction that ctx carries, or in one of its own.
// An error of the steps undoes what a transaction of its own wrote.
func (s *Tables) write(ctx context.Context, steps func(ctx context.Context, tx *transaction) error) error {
	if tx := s.transactionOf(ctx); tx != nil {
		return steps(ctx, tx)
	}
	return s.transact(ctx, func(ctx context.Context, tx *transaction) (bool, error) {
		err := steps(ctx, tx)
		return err == nil, err
	})
}

// Together is LaunchWrites.Together. The transaction is committed also when the
// steps return an error, unless the database ended it: they have undone then
// what they could not announce.
func (s *Tables) Together(ctx context.Context, steps func(ctx context.Context) error) error {
	if s.transactionOf(ctx) != nil {
		return steps(ctx)
	}
	return s.transact(ctx, func(ctx context.Context, _ *transaction) (bool, error) {
		return true, steps(ctx)
	})
}

// errHungUp: the caller's time ended, and the transaction was not committed.
var errHungUp = errors.New("the caller's time ended")

// transact runs steps in one transaction and commits it when they say keep. It
// returns the error of the steps.
//
// When the database ended the transaction for a reason that passes (a deadlock,
// a lock not given in time, a lost connection), all of it runs again from the
// start, so steps change nothing but the transaction and what they report. An
// error that wraps ErrAnotherChange asks the caller to read the state again:
// with ErrStillChanging no attempt came through and nothing was written,
// without it nobody knows whether the last one did. Nothing runs again after
// an attempt whose end is unknown (committed).
func (s *Tables) transact(ctx context.Context, steps func(ctx context.Context, tx *transaction) (keep bool, err error)) error {
	pause := firstRepeat
	for attempt := 1; ; attempt++ {
		ended, err := s.attempt(ctx, steps)
		if ended {
			return err
		}
		if ctx.Err() != nil || attempt == attempts || !passes(err) {
			if ctx.Err() != nil || passes(err) {
				return fmt.Errorf("%w: %w: %w", ErrStillChanging, ErrAnotherChange, errors.Join(ctx.Err(), err))
			}
			return err
		}
		slog.Warn("store: a change of an organization runs again", "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(pause + upTo(pause)):
		}
		pause *= 2
	}
}

// upTo is a length of time below limit, by chance.
func upTo(limit time.Duration) time.Duration {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(limit)))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64())
}

// attempt runs steps once. ended says that err is the answer: the steps came to
// their end, and what they kept is committed.
func (s *Tables) attempt(ctx context.Context, steps func(ctx context.Context, tx *transaction) (keep bool, err error)) (ended bool, err error) {
	// The transaction ends with the caller, but not in the middle of a commit:
	// whoever hangs up then would leave a change whose end is unknown.
	own, cancel := context.WithTimeout(context.WithoutCancel(ctx), attemptLimit)
	defer cancel()
	follow := context.AfterFunc(ctx, cancel)
	defer follow()

	tx, err := s.begin(own)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.tx.Rollback() }() // after the commit there is nothing to roll back

	keep, err := steps(carry(own, tx), tx)
	switch {
	case tx.lost != nil:
		return false, tx.lost
	case !keep:
		return true, err
	case !follow():
		return false, errHungUp
	}
	if notSaid := tx.tx.Commit(); notSaid != nil {
		if done, unknown := s.committed(ctx, tx, notSaid); unknown != nil {
			return true, fmt.Errorf("%w: %w", ErrAnotherChange, unknown)
		} else if !done {
			return false, notSaid
		}
	}
	for _, do := range tx.after {
		do()
	}
	return true, err
}

func (s *Tables) begin(ctx context.Context) (*transaction, error) {
	// READ COMMITTED: a statement that waited for the lock of an Organization
	// then sees what its holder wrote.
	opened, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	tx := &transaction{tables: s, tx: opened}
	err = opened.QueryRowContext(ctx,
		`SELECT txid_current()::text, pg_postmaster_start_time()::text, set_config('lock_timeout', $1, true)`, lockWait,
	).Scan(&tx.number, &tx.server, new(string))
	if err != nil {
		return nil, errors.Join(err, opened.Rollback())
	}
	return tx, nil
}

// committed asks the database what became of a commit that it did not answer.
// An error says that nobody knows: the database does not answer, or the server
// is not the one of the transaction any more. After the move to another server
// the same number can belong to another transaction there.
func (s *Tables) committed(ctx context.Context, tx *transaction, notSaid error) (bool, error) {
	var said *pq.Error
	if errors.As(notSaid, &said) && said.Code.Class() != "57" {
		return false, nil // the database refused it
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attemptLimit)
	defer cancel()
	pause, err := firstRepeat, notSaid
	for ctx.Err() == nil {
		var status sql.NullString
		var server string
		err = s.db.QueryRowContext(ctx,
			`SELECT txid_status($1::bigint), pg_postmaster_start_time()::text`, tx.number).Scan(&status, &server)
		switch {
		case err != nil:
		case server != tx.server:
			return false, fmt.Errorf("the database started again during a commit: %w", notSaid)
		case status.String == "committed":
			return true, nil
		case status.String == "aborted":
			return false, nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
		pause *= 2
	}
	return false, fmt.Errorf("the database did not say whether the change is committed: %w", errors.Join(notSaid, err))
}

// passes: the same transaction can succeed when it runs again.
func passes(err error) bool {
	var said *pq.Error
	if errors.As(err, &said) {
		switch said.Code {
		case "40P01", "40001", "55P03", // deadlock, serialization failure, lock wait
			"57014", "57P01", "57P02", "57P03", // cancelled, the server goes or comes
			"53300": // too many connections
			return true
		}
		return said.Code.Class() == "08"
	}
	var network net.Error
	return errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, sql.ErrTxDone) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &network) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, errHungUp)
}

// waitingEvents takes the events of changes: it writes them into the outbox in
// the transaction of their change. tx is that transaction, nil when the context
// of an event carries it, as it does in a launch.
type waitingEvents struct {
	tables *Tables
	tx     *transaction
}

// Events is where the events of this store go. Nothing reaches the broker from
// here: the relay of the outbox brings it there.
func (s *Tables) Events() Events { return knownEvents{&waitingEvents{tables: s}} }

// Publish writes the event beside the record of its Organization, whose row is
// locked first: every change takes the two locks in this order. The topic is the
// old name of the stream; a row has the event's own subject.
func (w *waitingEvents) Publish(ctx context.Context, _ string, e *events.Event) error {
	subject := events.CanonicalSubject(e.Type)
	// What the outbox refuses, it refuses before the database is asked.
	if _, err := outbox.NewForOrganization(subject, e.TenantID, e.Data); err != nil {
		return err
	}
	insert := func(ctx context.Context, tx *transaction) error {
		if _, err := tx.exec(ctx, `SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE`, e.TenantID); err != nil {
			return err
		}
		id, err := outbox.InsertForOrganizationTx(ctx, tx.tx, subject, e.TenantID, e.Data)
		if err != nil {
			return tx.ends(err)
		}
		e.ID = id
		return nil
	}
	if w.tx != nil {
		return insert(ctx, w.tx)
	}
	return w.tables.write(ctx, insert)
}

// Close has nothing to close: the database belongs to the caller of NewTables.
func (w *waitingEvents) Close() {}

// waiting is the transaction that the events given to out wait for; nil when
// they go out at once.
func waiting(ctx context.Context, out Events) *transaction {
	if known, ok := out.(knownEvents); ok {
		out = known.Events
	}
	w, ok := out.(*waitingEvents)
	switch {
	case !ok:
		return nil
	case w.tx != nil:
		return w.tx
	}
	return w.tables.transactionOf(ctx)
}

// WithRecord says that events given to out are written in the transaction of
// their change, which holds its Organization meanwhile.
func WithRecord(out Events) bool {
	if known, ok := out.(knownEvents); ok {
		out = known.Events
	}
	_, ok := out.(*waitingEvents)
	return ok
}

// AfterWrite runs do when the change whose events go to out stands: at once
// where the events go out after the write, and after the commit where they are
// written with the record. The call to another service belongs here, because an
// Organization is not held while another service answers, and a change that is
// not committed has told nobody.
func AfterWrite(ctx context.Context, out Events, do func(ctx context.Context)) {
	tx := waiting(ctx, out)
	if tx == nil {
		do(ctx)
		return
	}
	tx.after = append(tx.after, func() {
		ctx, cancel := context.WithTimeout(carry(context.WithoutCancel(ctx), nil), HandOverLimit)
		defer cancel()
		do(ctx)
	})
}
