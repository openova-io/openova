// Package endedsessions is the server's own record of sessions that ended
// before their token expired: by a sign-out, or because a right was taken from
// the person.
//
// A session of the API or of the Organization services is a signed token. Its
// signature and its expiry say that it was given; they cannot say that it was
// ended since. This record says it. It lies in Valkey, so that every service
// and every replica reads the same one, and it is asked on every request that
// carries a session. The parent installation has no Valkey: the one replica of
// its API keeps the record on its own volume (see Directory).
//
//   - One session is ended by its id, kept until the token's own expiry.
//   - All sessions of a person are ended by a time: a session given at or
//     before that time is refused. The entry is kept for Lifetime, the longest
//     life of a session, after which no such session can exist.
//
// Every entry has a time to live, so the record does not grow.
//
// The check fails closed: when the record cannot be read, Check answers
// ErrUnavailable and the caller refuses the request, also a reading one. A
// process keeps no copy of an answer: a copy would let an ended session live
// on in the replica that holds it.
package endedsessions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrEnded refuses a session that was ended before its expiry.
	ErrEnded = errors.New("endedsessions: the session was ended")
	// ErrUnavailable means that the record could not be read or written. It
	// says nothing about the session.
	ErrUnavailable = errors.New("endedsessions: the record of ended sessions cannot be reached")
)

// Lifetime is the longest life of a session token that the API accepts (the
// sign-in session of eight hours; agent tokens and realm tokens live shorter).
const Lifetime = 8 * time.Hour

// skew is added to the life of an entry, so that a replica whose clock is a
// little behind does not accept a session whose entry has just gone.
const skew = 2 * time.Minute

const keyPrefix = "catalyst:ended-session:"

// Session is what the record needs to know about a verified token.
type Session struct {
	// ID names the session (never the token itself).
	ID string
	// Persons are the names of the person the session belongs to: the email
	// address and the sign-in server's subject. A session is ended when the
	// person was ended under any of them.
	Persons []string
	// IssuedAt is the time the session was given. The zero time is refused
	// as soon as any entry of the person exists.
	IssuedAt time.Time
	// Expires is the token's own expiry.
	Expires time.Time
}

// Store is the shared key-value store under the record.
type Store interface {
	// Read returns the value of each key, "" for a key that does not exist.
	Read(ctx context.Context, keys ...string) ([]string, error)
	// Write sets key to value for the time ttl.
	Write(ctx context.Context, key, value string, ttl time.Duration) error
}

// Record is the record of ended sessions. A nil Record is an installation
// without one (see FromEnvironment): it ends nothing and refuses nothing.
type Record struct {
	store Store
	now   func() time.Time
}

// New returns the record that lies in s.
func New(s Store) *Record { return &Record{store: s, now: time.Now} }

func sessionKey(id string) string { return keyPrefix + "id:" + digest(id) }

func personKey(person string) string {
	return keyPrefix + "person:" + digest(strings.ToLower(strings.TrimSpace(person)))
}

// digest keeps ids and addresses out of the store.
func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Check answers nil for a session that has not been ended, ErrEnded for one
// that has, and ErrUnavailable when the record cannot be read. It costs one
// round trip to the store.
func (r *Record) Check(ctx context.Context, s Session) error {
	if r == nil {
		return nil
	}
	if s.ID == "" {
		return fmt.Errorf("%w: the session has no id", ErrEnded)
	}
	keys := []string{sessionKey(s.ID)}
	for _, person := range s.Persons {
		if strings.TrimSpace(person) != "" {
			keys = append(keys, personKey(person))
		}
	}
	values, err := r.store.Read(ctx, keys...)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if len(values) != len(keys) {
		return fmt.Errorf("%w: %d answers for %d keys", ErrUnavailable, len(values), len(keys))
	}
	if values[0] != "" {
		return ErrEnded
	}
	for _, value := range values[1:] {
		if value == "" {
			continue
		}
		endedAt, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return fmt.Errorf("%w: unreadable time of the person's entry", ErrUnavailable)
		}
		// A token states its issue in whole seconds: one of the same second
		// may have been given before the end, so it is refused.
		if s.IssuedAt.Unix() <= endedAt {
			return ErrEnded
		}
	}
	return nil
}

// End ends one session on every replica, until the token's own expiry.
func (r *Record) End(ctx context.Context, s Session) error {
	if r == nil {
		return nil
	}
	if s.ID == "" {
		return errors.New("endedsessions: a session without an id cannot be ended")
	}
	left := s.Expires.Sub(r.now())
	if left <= 0 {
		return nil
	}
	return r.put(ctx, sessionKey(s.ID), "1", left+skew)
}

// EndPerson ends every session of the person whose token was issued up to now.
// A token issued later is accepted: after a new sign-in, and also when the
// realm renews a session of its own.
func (r *Record) EndPerson(ctx context.Context, person string) error {
	if r == nil {
		return nil
	}
	if strings.TrimSpace(person) == "" {
		return errors.New("endedsessions: no person named")
	}
	return r.put(ctx, personKey(person), strconv.FormatInt(r.now().Unix(), 10), Lifetime+skew)
}

func (r *Record) put(ctx context.Context, key, value string, ttl time.Duration) error {
	if err := r.store.Write(ctx, key, value, ttl); err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return nil
}
