package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/openova-io/openova/core/services/shared/outbox"
)

// The two subjects of the erasure of a person, docs/contracts/C3-event-subjects.yaml.
const (
	ErasureRequestedSubject = "catalyst.erasure.requested.v1"
	ErasureAnsweredSubject  = "catalyst.erasure.answered.v1"
)

// What the report of an erasure says of this service's rows.
const (
	erasedAccount   = "sign-in account (mail address, name, picture, password)"
	erasedProviders = "links to an account at an identity provider"
	erasedSessions  = "open sign-ins"
	keptAccount     = "another sign-in account with the same mail address"
	keptReason      = "the request names one account, and this is another one: it is erased by a request of its own"
)

// erasures keeps the answer to each erasure, by which a repeated request is
// known. It holds counts and the erasure's id, nothing of the person.
const erasureMigration = `
CREATE TABLE IF NOT EXISTS erasures (
    id TEXT PRIMARY KEY,
    answer JSONB NOT NULL,
    done_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
`

// ErrMalformedErasure refuses a request that does not say whom to erase.
var ErrMalformedErasure = errors.New("store: malformed erasure request")

var (
	erasureID     = regexp.MustCompile(`^[0-9a-f-]{36}$`)
	erasureDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type removedItems struct {
	What  string `json:"what"`
	Count int    `json:"count"`
}

type keptItems struct {
	What   string  `json:"what"`
	Count  int     `json:"count"`
	Reason string  `json:"reason"`
	Until  *string `json:"until"`
}

// erasureAnswer is docs/contracts/C3-erasure-answered-v1.schema.json.
type erasureAnswer struct {
	ErasureID string         `json:"erasureId"`
	Service   string         `json:"service"`
	Removed   []removedItems `json:"removed"`
	Kept      []keptItems    `json:"kept"`
}

// Erase removes the account userID with its links and open sign-ins, and
// queues the answer, in one transaction. endSessions ends the sessions the
// account still holds; it runs while the account's row is locked, so a sign-in
// that is under way gets no session afterwards, and when it fails nothing is
// erased.
//
// A person who signs in again with the same address gets a new account. The
// same request again only queues the same answer again: it never looks for the
// person a second time, so it cannot meet the new account.
func (s *Store) Erase(ctx context.Context, id, userID, addressDigest string, endSessions func(context.Context) error) error {
	if !erasureID.MatchString(id) || !erasureDigest.MatchString(addressDigest) || userID == "" {
		return ErrMalformedErasure
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: erase: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('erasure/' || $1, 0))`, id); err != nil {
		return fmt.Errorf("store: erase: lock: %w", err)
	}
	var answer []byte
	err = tx.QueryRowContext(ctx, `SELECT answer FROM erasures WHERE id = $1`, id).Scan(&answer)
	if errors.Is(err, sql.ErrNoRows) {
		if answer, err = eraseAccount(ctx, tx, id, userID, addressDigest); err != nil {
			return err
		}
		if err := endSessions(ctx); err != nil {
			return fmt.Errorf("store: erase: end the sessions: %w", err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO erasures (id, answer) VALUES ($1, $2)`, id, string(answer))
	}
	if err != nil {
		return fmt.Errorf("store: erase: the answer: %w", err)
	}
	if _, err := outbox.InsertTx(ctx, tx, ErasureAnsweredSubject, answer); err != nil {
		return fmt.Errorf("store: erase: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: erase: commit: %w", err)
	}
	return nil
}

// eraseAccount deletes the one account the request names. Links and sign-ins
// go with its row. An account with the same address and another id stays and
// is named: billing may hold an account of its own for it.
func eraseAccount(ctx context.Context, tx *sql.Tx, id, userID, addressDigest string) ([]byte, error) {
	answer := erasureAnswer{ErasureID: id, Service: "auth", Removed: []removedItems{}, Kept: []keptItems{}}
	var account string
	err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id::text = $1 FOR UPDATE`, userID).Scan(&account)
	switch {
	case errors.Is(err, sql.ErrNoRows): // another sign-in server's account
	case err != nil:
		return nil, fmt.Errorf("store: erase: find the account: %w", err)
	default:
		for _, part := range []struct{ what, query string }{
			{erasedSessions, `DELETE FROM refresh_tokens WHERE user_id = $1`},
			{erasedProviders, `DELETE FROM auth_providers WHERE user_id = $1`},
			{erasedAccount, `DELETE FROM users WHERE id = $1`},
		} {
			res, err := tx.ExecContext(ctx, part.query, account)
			if err != nil {
				return nil, fmt.Errorf("store: erase: %s: %w", part.what, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return nil, fmt.Errorf("store: erase: %s: %w", part.what, err)
			}
			if n > 0 {
				answer.Removed = append(answer.Removed, removedItems{What: part.what, Count: int(n)})
			}
		}
	}
	var others int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users
		WHERE encode(sha256(convert_to($1 || ':' || lower(btrim(email)), 'UTF8')), 'hex') = $2`, id, addressDigest).Scan(&others); err != nil {
		return nil, fmt.Errorf("store: erase: look for other accounts: %w", err)
	}
	if others > 0 {
		answer.Kept = append(answer.Kept, keptItems{What: keptAccount, Count: others, Reason: keptReason})
	}
	return json.Marshal(answer)
}

// Outbox is the table the relay sends the answers from.
func (s *Store) Outbox() *outbox.Table { return outbox.NewTable(s.db) }
