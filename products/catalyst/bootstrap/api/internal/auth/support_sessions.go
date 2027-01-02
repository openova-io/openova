package auth

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store/supportsessions"
)

// sweepLimit is how many sessions and removals one sweep works on together.
const sweepLimit = 8

// EndPerson begins to end every session that person (an address or a user id of
// the sign-in server) holds, and every support session the person opened. It
// writes the intent down before the access is taken away (a write-ahead
// record); an error means that it could not, and the access must then stay. A
// user id is removed together with the address the sign-in server has for it,
// so the access stays while that server cannot be asked.
//
// settle(true) says that the access is gone: the sessions are refused from then
// on, by every replica, also after a restart and after a new grant. settle(false)
// says that it still stands, and nothing ends. Without settle the sessions end
// after supportsessions.Undecided.
func (st *Standing) EndPerson(ctx context.Context, record *endedsessions.Record, person string) (settle func(ctx context.Context, gone bool), err error) {
	if st == nil { // no session is checked here
		return func(ctx context.Context, gone bool) {
			if gone {
				record.EndPersonUntilWritten(ctx, slog.Default(), person)
			}
		}, nil
	}
	names, err := st.names(ctx, person)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSessionCheckUnavailable, err)
	}
	var removals []supportsessions.Removal
	for _, name := range names {
		removal, err := st.register.Begin(st.now(), name)
		if err != nil {
			st.withdraw(removals)
			return nil, fmt.Errorf("%w: %w", ErrSessionCheckUnavailable, err)
		}
		removals = append(removals, removal)
	}
	return func(ctx context.Context, gone bool) {
		if !gone {
			st.withdraw(removals)
			return
		}
		for _, removal := range removals {
			if err := st.register.Confirm(st.now(), removal); err != nil {
				slog.Error("the end of a person's sessions is not confirmed; they end within a minute", "err", err)
			}
			if err := record.EndPerson(ctx, removal.Person); err != nil {
				record.EndPersonUntilWritten(ctx, slog.Default(), removal.Person)
			} else {
				st.mu.Lock()
				st.recorded[removal] = true
				st.mu.Unlock()
			}
		}
		st.follow(ctx, record, true)
	}, nil
}

func (st *Standing) withdraw(removals []supportsessions.Removal) {
	for _, removal := range removals {
		if err := st.register.Withdraw(removal); err != nil {
			slog.Warn("a person keeps the access, but the sessions end: the removal could not be withdrawn", "err", err)
		}
	}
}

// names is person and, for a user id, the address of that user as well. A user
// the sign-in server does not have has none.
func (st *Standing) names(ctx context.Context, person string) ([]string, error) {
	person = strings.TrimSpace(person)
	if person == "" || strings.Contains(person, "@") || st.users == nil {
		return []string{person}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, standingTimeout)
	defer cancel()
	email, err := st.users.UserEmail(ctx, person)
	if err != nil {
		return nil, fmt.Errorf("the address of the user cannot be read: %w", err)
	}
	if email = strings.TrimSpace(email); email == "" {
		return []string{person}, nil
	}
	return []string{person, email}, nil
}

// keep writes the support session s down, with the user id of its opener unless
// it is refused, and says whether a removal ended it.
func (st *Standing) keep(ctx context.Context, s supportsessions.Session, refused bool) (ended bool, err error) {
	opener := ""
	if !refused && st.users != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), standingTimeout)
		defer cancel()
		if opener, err = st.users.UserIDByEmail(ctx, s.Initiator); err != nil {
			return false, fmt.Errorf("the user who opened the support session cannot be read: %w", err)
		}
	}
	if err := st.register.Keep(s, opener); err != nil {
		return false, err
	}
	_, ended, err = st.register.Look(st.now(), s)
	return ended, err
}

// Resume takes up what an earlier run of the program left open. What fails is
// tried again at the requests that follow.
func (st *Standing) Resume(record *endedsessions.Record) {
	if st != nil {
		st.follow(context.Background(), record, true)
	}
}

// follow starts a sweep of the register when the last one is standingLife ago,
// or at once with force. A support user is an administrator to each application
// that signs in at the sign-in server, and a browser that uses only those sends
// no request here: so the requests of everybody else carry the sweep. No timer
// starts one. The request neither waits for the sweep nor cuts it.
func (st *Standing) follow(ctx context.Context, record *endedsessions.Record, force bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	switch {
	case st.sweeping:
		st.again = st.again || force
	case force || now.Sub(st.swept) >= standingLife:
		st.sweeping, st.swept = true, now
		go st.sweepAll(context.WithoutCancel(ctx), record, now)
	}
}

func (st *Standing) sweepAll(ctx context.Context, record *endedsessions.Record, now time.Time) {
	for {
		st.sweep(ctx, record, now)
		st.mu.Lock()
		if !st.again {
			st.sweeping = false
			st.mu.Unlock()
			return
		}
		st.again = false
		now = st.now()
		st.mu.Unlock()
	}
}

// sweep looks at every support session and every removal that is not done with.
func (st *Standing) sweep(ctx context.Context, record *endedsessions.Record, now time.Time) {
	kept, removals, err := st.register.Open(now)
	if err != nil {
		slog.Warn("the register of support sessions cannot be read in full; trying again", "err", err)
	}
	st.mu.Lock()
	maps.DeleteFunc(st.endings, func(_ string, first time.Time) bool { return now.Sub(first) > 2*endedsessions.Lifetime })
	st.mu.Unlock()
	var work errgroup.Group
	work.SetLimit(sweepLimit)
	for _, removal := range removals {
		work.Go(func() error { st.tell(ctx, record, now, removal); return nil })
	}
	for _, s := range kept {
		work.Go(func() error { st.look(ctx, record, now, s); return nil })
	}
	_ = work.Wait() // each logs its own failure
}

// tell passes a removal on: to the record that the other services read, and to
// the sign-in server, which would renew the person's sign-in without a word.
func (st *Standing) tell(ctx context.Context, record *endedsessions.Record, now time.Time, removal supportsessions.Removal) {
	st.mu.Lock()
	recorded := st.recorded[removal]
	st.mu.Unlock()
	if !recorded {
		if err := record.EndPerson(ctx, removal.Person); err != nil {
			slog.Warn("the sessions of a person whose access was removed are not in the record yet; trying again", "err", err)
			return
		}
		st.mu.Lock()
		st.recorded[removal] = true // once: a second time would end a newer sign-in
		st.mu.Unlock()
	}
	if !st.endSupportSessions(ctx, removal.Person) {
		return
	}
	if err := st.register.Told(now, removal); err != nil {
		slog.Warn("a removal stays open in the register; trying again", "err", err)
		return
	}
	st.mu.Lock()
	delete(st.recorded, removal)
	st.mu.Unlock()
}

// look ends the support session s once it is refused, and the sessions of its
// support user at the sign-in server twice, standingLife apart: the second
// ending meets a sign-in that was under way at the first.
func (st *Standing) look(ctx context.Context, record *endedsessions.Record, now time.Time, s supportsessions.Kept) {
	if !s.Ended {
		_, ended, err := st.register.Look(now, s.Session)
		if err == nil && !ended {
			refusal, _ := st.refusal(ctx, standingKey{session: s.ID, person: Person{Email: s.Email, CodeUser: s.CodeUser,
				RealmUser: s.RealmUser, Initiator: s.Initiator, Admin: s.Admin}})
			if refusal == "" {
				return
			}
		}
		if err == nil {
			err = st.register.End(s.Session)
		}
		if err != nil {
			slog.Warn("the end of a support session is not written down yet; trying again", "err", err)
			return
		}
	}
	st.mu.Lock()
	first, again := st.endings[s.ID]
	st.mu.Unlock()
	if again && now.Sub(first) < standingLife {
		return
	}
	if err := record.End(ctx, endedsessions.Session{ID: s.ID, Expires: s.Expires}); err != nil {
		slog.Warn("an ended support session is not in the record yet; trying again", "err", err)
		return
	}
	if s.Email != "" && !st.endSupportSessions(ctx, s.Email) {
		return
	}
	if again {
		if err := st.register.Settle(s.Session); err != nil {
			slog.Warn("an ended support session stays open in the register; trying again", "err", err)
			return
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if again {
		delete(st.endings, s.ID)
	} else {
		st.endings[s.ID] = now
	}
}

func (st *Standing) endSupportSessions(ctx context.Context, person string) bool {
	if st.endSupport == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, realmSessionsTimeout)
	defer cancel()
	if err := st.endSupport(ctx, person); err != nil {
		slog.Warn("the sessions of a user at the sign-in server are not ended yet; trying again", "err", err)
		return false
	}
	return true
}
