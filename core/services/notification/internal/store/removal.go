package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/lib/pq"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
)

// DeleteNotices removes the notices with their keys and their deliveries. An
// event that has not left yet stays without its notice and still goes out: the
// use it reports has happened.
//
// Settle and Expire take the outbox row first and the notice after it. The same
// order here lets the two wait for each other, not lock each other out.
func DeleteNotices(ctx context.Context, tx *sql.Tx, ids []string) error {
	for _, query := range []string{
		`SELECT id FROM outbox WHERE notice_id = ANY($1) ORDER BY id FOR UPDATE`,
		`UPDATE outbox SET notice_id = NULL WHERE notice_id = ANY($1) AND kind = 'event' AND done_at IS NULL`,
		`DELETE FROM outbox WHERE notice_id = ANY($1)`,
		`DELETE FROM notices WHERE id = ANY($1)`,
	} {
		if _, err := tx.ExecContext(ctx, query, pq.Array(ids)); err != nil {
			return err
		}
	}
	return nil
}

// The subject and the name under which this service answers an erasure.
const (
	subjectErased  = "catalyst.erasure.answered.v1"
	erasureService = "notification"
)

// ErrMalformedErasure is a request that no repetition can make readable.
var ErrMalformedErasure = errors.New("store: malformed erasure request")

var (
	erasureID     = regexp.MustCompile(`^[0-9a-f-]{36}$`)
	erasureDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// erasureAnswer is docs/contracts/C3-erasure-answered-v1.schema.json.
type erasureAnswer struct {
	ErasureID string        `json:"erasureId"`
	Service   string        `json:"service"`
	Removed   []erasedItems `json:"removed"`
	Kept      []keptItems   `json:"kept"`
}

type erasedItems struct {
	What  string `json:"what"`
	Count int    `json:"count"`
}

type keptItems struct {
	What   string `json:"what"`
	Count  int    `json:"count"`
	Reason string `json:"reason"`
	Until  string `json:"until"` // a date
}

// Erase removes every notice to one person and queues the answer, both in one
// transaction. The same request again queues the first answer again.
//
// The digest is the hex SHA-256 of "<erasure id>:<address, trimmed, in lower
// case>". It is compared with the addresses this service still holds, and each
// match also names the older notices of the same person by their keyed hash.
func (p *Postgres) Erase(ctx context.Context, id, digest string) error {
	if !erasureID.MatchString(id) || !erasureDigest.MatchString(digest) {
		return ErrMalformedErasure
	}
	return p.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('erasure/' || $1, 0))`, id); err != nil {
			return err
		}
		now := p.now()
		var answer json.RawMessage
		err := tx.QueryRowContext(ctx, `SELECT answer FROM erasures WHERE id = $1`, id).Scan(&answer)
		if errors.Is(err, sql.ErrNoRows) {
			if answer, err = erase(ctx, tx, id, digest); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO erasures (id, answer, done_at) VALUES ($1, $2, $3)`, id, string(answer), now)
		}
		if err != nil {
			return err
		}
		return p.addEvent(ctx, tx, "", caller.Caller{}, subjectErased, now, answer)
	})
}

func erase(ctx context.Context, tx *sql.Tx, id, digest string) (json.RawMessage, error) {
	const theirs = `FROM notices WHERE recipient_hash IN (SELECT recipient_hash FROM notices
		WHERE recipient->>'mail' IS NOT NULL
		  AND encode(sha256(convert_to($1 || ':' || lower(btrim(recipient->>'mail')), 'UTF8')), 'hex') = $2)`
	answer := erasureAnswer{ErasureID: id, Service: erasureService, Removed: []erasedItems{}, Kept: []keptItems{}}
	var passedOn int
	var last sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT count(*), max(created_at) `+theirs+` AND channel = 'parent'`, id, digest).
		Scan(&passedOn, &last); err != nil {
		return nil, err
	}
	ids, err := column(ctx, tx, `SELECT id `+theirs, id, digest)
	if err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		if err := DeleteNotices(ctx, tx, ids); err != nil {
			return nil, err
		}
		answer.Removed = append(answer.Removed, erasedItems{What: "notices sent to the person", Count: len(ids)})
	}
	if passedOn > 0 {
		answer.Kept = append(answer.Kept, keptItems{
			What:  "copies of these notices at the parent Sovereign that sent them",
			Count: passedOn,
			Reason: fmt.Sprintf("the parent Sovereign deletes the address %d days after it sent a notice, and the notice after %d days",
				int(eraseAfter/(24*time.Hour)), int(deleteAfter/(24*time.Hour))),
			Until: last.Time.UTC().Add(deleteAfter).Format(time.DateOnly),
		})
	}
	out, err := json.Marshal(answer)
	if err != nil {
		return nil, errors.New("store: encode the answer to an erasure")
	}
	return out, nil
}
