package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"

	"github.com/lib/pq"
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
